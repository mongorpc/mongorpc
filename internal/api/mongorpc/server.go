// Package mongorpc provides the gRPC service implementations.
package mongorpc

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	mongorpcv1 "github.com/mongorpc/mongorpc/gen/mongorpc/v1"
	"github.com/mongorpc/mongorpc/internal/auth"
	"github.com/mongorpc/mongorpc/internal/repository/mongodb"
	"github.com/mongorpc/mongorpc/internal/rules"
)

// Server implements the MongoRPC gRPC service.
type Server struct {
	mongorpcv1.UnimplementedMongoRPCServer
	db          *mongodb.Client
	rules       *rules.Engine
	adminKey    string
	adminSecret string

	watchHeartbeat time.Duration
	preImages      preImageState
	idem           idempotencyState
}

// DefaultWatchHeartbeat is how often an idle Watch stream sends its latest
// resume token when no heartbeat interval is configured.
const DefaultWatchHeartbeat = 10 * time.Second

// SetWatchHeartbeat sets how long a Watch stream may go without sending
// anything before it sends an event-less response carrying its latest resume
// token. Zero or less restores the default.
func (s *Server) SetWatchHeartbeat(d time.Duration) {
	s.watchHeartbeat = d
}

// errNotReadable marks a document the caller's read rule denies.
var errNotReadable = errors.New("not readable")

// docReadCheck returns a function that reports whether the caller may read a
// document of the collection. Read rules are evaluated per document, with
// `existing` set to the document, for every RPC that returns documents
// (GetDocument, ListDocuments, RunQuery, BatchGetDocuments and Watch); the
// request-level check skips them, so these handlers must call this.
func (s *Server) docReadCheck(ctx context.Context, database, collection string) func(bson.M) bool {
	if s.rules == nil || s.isAdmin(ctx) {
		return func(bson.M) bool { return true }
	}
	principal := auth.FromContext(ctx)
	return func(doc bson.M) bool {
		return s.ruleAllowsRead(ctx, database, collection, principal, doc)
	}
}

// ruleAllowsRead evaluates the read rule against one document. Evaluation
// errors deny.
func (s *Server) ruleAllowsRead(ctx context.Context, database, collection string, principal *auth.Principal, doc map[string]interface{}) bool {
	return s.ruleAllowsDoc(ctx, rules.OpRead, database, collection, principal, nil, doc)
}

// ruleAllowsDoc evaluates the rule for op against one stored document, with
// `existing` set to it and `incoming` to the write's data. A nil doc means
// there is no stored document (an upsert that inserts). Evaluation errors
// deny.
func (s *Server) ruleAllowsDoc(ctx context.Context, op rules.Operation, database, collection string, principal *auth.Principal, incoming, doc map[string]interface{}) bool {
	if doc != nil {
		if id, ok := doc["_id"].(bson.ObjectID); ok {
			// Rules compare ids as hex strings.
			copied := make(map[string]interface{}, len(doc))
			for k, v := range doc {
				copied[k] = v
			}
			copied["_id"] = id.Hex()
			doc = copied
		}
	}
	ruleReq := &rules.Request{
		Operation:    op,
		Database:     database,
		Collection:   collection,
		IncomingData: incoming,
		ExistingData: doc,
	}
	if id, ok := doc["_id"].(string); ok {
		ruleReq.DocumentID = id
	}
	rules.ApplyPrincipal(ruleReq, principal)

	allowed, err := s.rules.Evaluate(ctx, ruleReq)
	if err != nil {
		slog.Debug("Rule denied a document", "operation", op, "database", database, "collection", collection, "error", err)
		return false
	}
	return allowed
}

// readBack returns the document filter selects, or nil when it is missing
// or the caller's read rule denies it.
func (s *Server) readBack(ctx context.Context, coll *mongo.Collection, database, collection string, filter bson.D) *mongorpcv1.Document {
	raw, err := coll.FindOne(ctx, filter).Raw()
	if err != nil {
		return nil
	}
	current, err := decodeDoc(raw)
	if err != nil || !s.docReadCheck(ctx, database, collection)(current) {
		return nil
	}
	doc, _ := bsonToDocument(current)
	return doc
}

func (s *Server) watchHeartbeatInterval() time.Duration {
	if s.watchHeartbeat <= 0 {
		return DefaultWatchHeartbeat
	}
	return s.watchHeartbeat
}

// NewServer creates a new MongoRPC server.
func NewServer(db *mongodb.Client, rules *rules.Engine, adminKey, adminSecret string) *Server {
	return &Server{
		db:          db,
		rules:       rules,
		adminKey:    adminKey,
		adminSecret: adminSecret,
	}
}

// isAdmin reports whether the caller is a verified admin: either the
// authentication interceptor attached an admin principal, or the request
// carries the configured admin key and secret.
func (s *Server) isAdmin(ctx context.Context) bool {
	if p := auth.FromContext(ctx); p != nil && p.IsAdmin {
		return true
	}

	if s.adminKey == "" || s.adminSecret == "" {
		return false // Admin not configured
	}

	md, ok := metadata.FromIncomingContext(ctx)
	if !ok {
		return false
	}

	keys := md.Get("x-admin-key")
	secrets := md.Get("x-admin-secret")

	if len(keys) == 0 || len(secrets) == 0 {
		return false
	}

	keyOK := subtle.ConstantTimeCompare([]byte(keys[0]), []byte(s.adminKey)) == 1
	secretOK := subtle.ConstantTimeCompare([]byte(secrets[0]), []byte(s.adminSecret)) == 1
	return keyOK && secretOK
}

// GetDocument retrieves a single document by ID.
func (s *Server) GetDocument(ctx context.Context, req *mongorpcv1.GetDocumentRequest) (*mongorpcv1.GetDocumentResponse, error) {
	if req.Database == "" || req.Collection == "" {
		return nil, status.Error(codes.InvalidArgument, "database and collection are required")
	}
	if req.Id == nil || req.Id.Hex == "" {
		return nil, status.Error(codes.InvalidArgument, "document id is required")
	}

	slog.Debug("GetDocument", "database", req.Database, "collection", req.Collection, "id", req.Id.Hex)

	// Parse ObjectID
	objectID, err := bson.ObjectIDFromHex(req.Id.Hex)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid object id: %v", err)
	}

	// Build filter
	filter := bson.D{{Key: "_id", Value: objectID}}

	// Get collection
	coll := s.db.Client().Database(req.Database).Collection(req.Collection)

	// Find document
	raw, err := coll.FindOne(ctx, filter).Raw()
	if err != nil {
		if err == mongo.ErrNoDocuments {
			return &mongorpcv1.GetDocumentResponse{Found: false}, nil
		}
		return nil, status.Errorf(codes.Internal, "failed to get document: %v", err)
	}
	result, err := decodeDoc(raw)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to decode document: %v", err)
	}
	if !s.docReadCheck(ctx, req.Database, req.Collection)(result) {
		return nil, status.Error(codes.PermissionDenied, "access denied")
	}

	// Convert to proto Document
	doc, err := bsonToDocument(result)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to convert document: %v", err)
	}

	return &mongorpcv1.GetDocumentResponse{
		Document: doc,
		Found:    true,
	}, nil
}

// createDocument creates a new document.
func (s *Server) createDocument(ctx context.Context, req *mongorpcv1.CreateDocumentRequest) (*mongorpcv1.CreateDocumentResponse, error) {
	if req.Database == "" || req.Collection == "" {
		return nil, status.Error(codes.InvalidArgument, "database and collection are required")
	}
	if req.Document == nil {
		return nil, status.Error(codes.InvalidArgument, "document is required")
	}

	slog.Debug("CreateDocument", "database", req.Database, "collection", req.Collection)

	// Convert proto Document to BSON
	doc, err := documentToBSON(req.Document)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid document: %v", err)
	}

	// Get collection
	coll := s.db.Client().Database(req.Database).Collection(req.Collection)

	// Insert document
	result, err := coll.InsertOne(ctx, doc)
	if err != nil {
		if mongo.IsDuplicateKeyError(err) {
			return nil, status.Errorf(codes.AlreadyExists, "document already exists: %v", err)
		}
		return nil, status.Errorf(codes.Internal, "failed to insert document: %v", err)
	}

	// Get inserted ID
	insertedID, ok := result.InsertedID.(bson.ObjectID)
	if !ok {
		return nil, status.Error(codes.Internal, "unexpected inserted id type")
	}

	// Return created document with ID
	if req.Document.Fields == nil {
		req.Document.Fields = make(map[string]*mongorpcv1.Value)
	}
	req.Document.Fields["_id"] = &mongorpcv1.Value{
		ValueType: &mongorpcv1.Value_ObjectIdValue{
			ObjectIdValue: &mongorpcv1.ObjectId{Hex: insertedID.Hex()},
		},
	}
	req.Document.Id = &mongorpcv1.ObjectId{Hex: insertedID.Hex()}

	return &mongorpcv1.CreateDocumentResponse{
		Document: req.Document,
		WriteResult: &mongorpcv1.WriteResult{
			InsertedCount: 1,
		},
	}, nil
}

// deleteDocument deletes a document by ID.
func (s *Server) deleteDocument(ctx context.Context, req *mongorpcv1.DeleteDocumentRequest) (*mongorpcv1.DeleteDocumentResponse, error) {
	if req.Database == "" || req.Collection == "" {
		return nil, status.Error(codes.InvalidArgument, "database and collection are required")
	}
	if req.Id == nil || req.Id.Hex == "" {
		return nil, status.Error(codes.InvalidArgument, "document id is required")
	}

	slog.Debug("DeleteDocument", "database", req.Database, "collection", req.Collection, "id", req.Id.Hex)

	// Parse ObjectID
	objectID, err := bson.ObjectIDFromHex(req.Id.Hex)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid object id: %v", err)
	}

	// Build filter
	filter := bson.D{{Key: "_id", Value: objectID}}

	// Get collection
	coll := s.db.Client().Database(req.Database).Collection(req.Collection)

	// Delete document, checking a delete rule that reads `existing`
	// against the stored document.
	var deleted int64
	if w := s.writeRule(ctx, rules.OpDelete, req.Database, req.Collection, nil); w != nil {
		if deleted, err = w.deleteOne(ctx, coll, filter); err != nil {
			return nil, writeError("failed to delete document", err)
		}
	} else {
		result, err := coll.DeleteOne(ctx, filter)
		if err != nil {
			return nil, status.Errorf(codes.Internal, "failed to delete document: %v", err)
		}
		deleted = result.DeletedCount
	}

	return &mongorpcv1.DeleteDocumentResponse{
		WriteResult: &mongorpcv1.WriteResult{
			DeletedCount: deleted,
		},
	}, nil
}

// ListDocuments lists documents in a collection.
func (s *Server) ListDocuments(ctx context.Context, req *mongorpcv1.ListDocumentsRequest) (*mongorpcv1.ListDocumentsResponse, error) {
	if req.Database == "" || req.Collection == "" {
		return nil, status.Error(codes.InvalidArgument, "database and collection are required")
	}

	slog.Debug("ListDocuments", "database", req.Database, "collection", req.Collection)

	// Get collection
	coll := s.db.Client().Database(req.Database).Collection(req.Collection)

	// Build filter
	filter := bson.D{}
	if req.Filter != nil {
		var err error
		filter, err = filterToBSON(req.Filter)
		if err != nil {
			return nil, status.Errorf(codes.InvalidArgument, "invalid filter: %v", err)
		}
	}

	// Build find options
	findOpts := options.Find()
	if req.PageSize > 0 {
		findOpts.SetLimit(int64(req.PageSize))
	}
	if len(req.Sort) > 0 {
		sortDoc := bson.D{}
		for _, order := range req.Sort {
			direction := 1
			if order.Direction == mongorpcv1.SortDirection_DESCENDING {
				direction = -1
			}
			sortDoc = append(sortDoc, bson.E{Key: order.Field, Value: direction})
		}
		findOpts.SetSort(sortDoc)
	}

	// Execute query
	cursor, err := coll.Find(ctx, filter, findOpts)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to query documents: %v", err)
	}
	defer cursor.Close(ctx)

	canRead := s.docReadCheck(ctx, req.Database, req.Collection)

	// Collect results
	var documents []*mongorpcv1.Document
	for cursor.Next(ctx) {
		result, err := decodeDoc(cursor.Current)
		if err != nil {
			return nil, status.Errorf(codes.Internal, "failed to decode document: %v", err)
		}
		if !canRead(result) {
			continue
		}

		doc, err := bsonToDocument(result)
		if err != nil {
			return nil, status.Errorf(codes.Internal, "failed to convert document: %v", err)
		}
		documents = append(documents, doc)
	}

	if err := cursor.Err(); err != nil {
		return nil, status.Errorf(codes.Internal, "cursor error: %v", err)
	}

	return &mongorpcv1.ListDocumentsResponse{
		Documents: documents,
	}, nil
}

// bsonToDocument converts a BSON map to a proto Document.
func bsonToDocument(m bson.M) (*mongorpcv1.Document, error) {
	doc := &mongorpcv1.Document{
		Fields: make(map[string]*mongorpcv1.Value),
	}

	for key, val := range m {
		protoVal, err := bsonToValue(val)
		if err != nil {
			return nil, fmt.Errorf("failed to convert field %s: %w", key, err)
		}
		doc.Fields[key] = protoVal

		if key == "_id" {
			if v, ok := protoVal.ValueType.(*mongorpcv1.Value_ObjectIdValue); ok {
				doc.Id = v.ObjectIdValue
			}
		}
	}

	return doc, nil
}

// bsonToValue converts a BSON value to a proto Value.
func bsonToValue(v interface{}) (*mongorpcv1.Value, error) {
	if v == nil {
		return &mongorpcv1.Value{
			ValueType: &mongorpcv1.Value_NullValue{},
		}, nil
	}

	switch val := v.(type) {
	case bson.ObjectID:
		return &mongorpcv1.Value{
			ValueType: &mongorpcv1.Value_ObjectIdValue{
				ObjectIdValue: &mongorpcv1.ObjectId{Hex: val.Hex()},
			},
		}, nil
	case string:
		return &mongorpcv1.Value{
			ValueType: &mongorpcv1.Value_StringValue{StringValue: val},
		}, nil
	case int32:
		return &mongorpcv1.Value{
			ValueType: &mongorpcv1.Value_Int32Value{Int32Value: val},
		}, nil
	case int64:
		return &mongorpcv1.Value{
			ValueType: &mongorpcv1.Value_Int64Value{Int64Value: val},
		}, nil
	case int:
		return &mongorpcv1.Value{
			ValueType: &mongorpcv1.Value_Int64Value{Int64Value: int64(val)},
		}, nil
	case float64:
		return &mongorpcv1.Value{
			ValueType: &mongorpcv1.Value_DoubleValue{DoubleValue: val},
		}, nil
	case bool:
		return &mongorpcv1.Value{
			ValueType: &mongorpcv1.Value_BooleanValue{BooleanValue: val},
		}, nil
	case bson.M:
		mapVal := &mongorpcv1.MapValue{
			Fields: make(map[string]*mongorpcv1.Value),
		}
		for k, v := range val {
			fieldVal, err := bsonToValue(v)
			if err != nil {
				return nil, err
			}
			mapVal.Fields[k] = fieldVal
		}
		return &mongorpcv1.Value{
			ValueType: &mongorpcv1.Value_MapValue{MapValue: mapVal},
		}, nil
	case bson.A:
		arrayVal := &mongorpcv1.ArrayValue{
			Values: make([]*mongorpcv1.Value, 0, len(val)),
		}
		for _, item := range val {
			itemVal, err := bsonToValue(item)
			if err != nil {
				return nil, err
			}
			arrayVal.Values = append(arrayVal.Values, itemVal)
		}
		return &mongorpcv1.Value{
			ValueType: &mongorpcv1.Value_ArrayValue{ArrayValue: arrayVal},
		}, nil
	case bson.D:
		m := make(bson.M, len(val))
		for _, e := range val {
			m[e.Key] = e.Value
		}
		return bsonToValue(m)
	case []interface{}:
		return bsonToValue(bson.A(val))
	case map[string]interface{}:
		return bsonToValue(bson.M(val))
	case float32:
		return &mongorpcv1.Value{ValueType: &mongorpcv1.Value_DoubleValue{DoubleValue: float64(val)}}, nil
	case bson.DateTime:
		return &mongorpcv1.Value{ValueType: &mongorpcv1.Value_TimestampValue{TimestampValue: timestamppb.New(val.Time())}}, nil
	case time.Time:
		return &mongorpcv1.Value{ValueType: &mongorpcv1.Value_TimestampValue{TimestampValue: timestamppb.New(val)}}, nil
	case bson.Timestamp:
		// Internal oplog timestamp: seconds, with the increment in nanos.
		ts := &timestamppb.Timestamp{Seconds: int64(val.T)}
		if val.I <= 999_999_999 {
			ts.Nanos = int32(val.I)
		}
		return &mongorpcv1.Value{ValueType: &mongorpcv1.Value_TimestampValue{TimestampValue: ts}}, nil
	case bson.Decimal128:
		return &mongorpcv1.Value{ValueType: &mongorpcv1.Value_Decimal128Value{Decimal128Value: &mongorpcv1.Decimal128{Value: val.String()}}}, nil
	case bson.Binary:
		if (val.Subtype == bson.TypeBinaryUUID || val.Subtype == bson.TypeBinaryUUIDOld) && len(val.Data) == 16 {
			if u, err := uuid.FromBytes(val.Data); err == nil {
				return &mongorpcv1.Value{ValueType: &mongorpcv1.Value_UuidValue{UuidValue: &mongorpcv1.UUID{Value: u.String()}}}, nil
			}
		}
		return &mongorpcv1.Value{ValueType: &mongorpcv1.Value_BytesValue{BytesValue: val.Data}}, nil
	case []byte:
		return &mongorpcv1.Value{ValueType: &mongorpcv1.Value_BytesValue{BytesValue: val}}, nil
	case bson.Regex:
		return &mongorpcv1.Value{ValueType: &mongorpcv1.Value_RegexValue{RegexValue: &mongorpcv1.Regex{Pattern: val.Pattern, Options: val.Options}}}, nil
	case bson.MinKey:
		return &mongorpcv1.Value{ValueType: &mongorpcv1.Value_MinKeyValue{MinKeyValue: &mongorpcv1.MinKey{}}}, nil
	case bson.MaxKey:
		return &mongorpcv1.Value{ValueType: &mongorpcv1.Value_MaxKeyValue{MaxKeyValue: &mongorpcv1.MaxKey{}}}, nil
	case bson.Null, bson.Undefined:
		return &mongorpcv1.Value{ValueType: &mongorpcv1.Value_NullValue{}}, nil
	default:
		// For unknown types, convert to string representation
		return &mongorpcv1.Value{
			ValueType: &mongorpcv1.Value_StringValue{StringValue: fmt.Sprintf("%v", val)},
		}, nil
	}
}

// documentToBSON converts a proto Document to a BSON document.
func documentToBSON(doc *mongorpcv1.Document) (bson.D, error) {
	if doc == nil || doc.Fields == nil {
		return bson.D{}, nil
	}

	result := bson.D{}
	for key, val := range doc.Fields {
		bsonVal, err := valueToBSON(val)
		if err != nil {
			return nil, fmt.Errorf("failed to convert field %s: %w", key, err)
		}
		result = append(result, bson.E{Key: key, Value: bsonVal})
	}

	return result, nil
}

// valueToBSON converts a proto Value to a BSON value.
func valueToBSON(val *mongorpcv1.Value) (interface{}, error) {
	if val == nil {
		return nil, nil
	}

	switch v := val.ValueType.(type) {
	case *mongorpcv1.Value_NullValue:
		return nil, nil
	case *mongorpcv1.Value_BooleanValue:
		return v.BooleanValue, nil
	case *mongorpcv1.Value_Int32Value:
		return v.Int32Value, nil
	case *mongorpcv1.Value_Int64Value:
		return v.Int64Value, nil
	case *mongorpcv1.Value_DoubleValue:
		return v.DoubleValue, nil
	case *mongorpcv1.Value_StringValue:
		return v.StringValue, nil
	case *mongorpcv1.Value_BytesValue:
		return v.BytesValue, nil
	case *mongorpcv1.Value_ObjectIdValue:
		if v.ObjectIdValue == nil {
			return nil, nil
		}
		return bson.ObjectIDFromHex(v.ObjectIdValue.Hex)
	case *mongorpcv1.Value_MapValue:
		if v.MapValue == nil {
			return bson.M{}, nil
		}
		result := bson.M{}
		for k, fieldVal := range v.MapValue.Fields {
			bsonVal, err := valueToBSON(fieldVal)
			if err != nil {
				return nil, err
			}
			result[k] = bsonVal
		}
		return result, nil
	case *mongorpcv1.Value_ArrayValue:
		if v.ArrayValue == nil {
			return bson.A{}, nil
		}
		result := make(bson.A, 0, len(v.ArrayValue.Values))
		for _, itemVal := range v.ArrayValue.Values {
			bsonVal, err := valueToBSON(itemVal)
			if err != nil {
				return nil, err
			}
			result = append(result, bsonVal)
		}
		return result, nil
	case *mongorpcv1.Value_TimestampValue:
		if v.TimestampValue == nil {
			return nil, nil
		}
		if err := v.TimestampValue.CheckValid(); err != nil {
			return nil, fmt.Errorf("invalid timestamp: %w", err)
		}
		return bson.NewDateTimeFromTime(v.TimestampValue.AsTime()), nil
	case *mongorpcv1.Value_Decimal128Value:
		if v.Decimal128Value == nil {
			return nil, nil
		}
		d, err := bson.ParseDecimal128(v.Decimal128Value.Value)
		if err != nil {
			return nil, fmt.Errorf("invalid decimal128 %q: %w", v.Decimal128Value.Value, err)
		}
		return d, nil
	case *mongorpcv1.Value_UuidValue:
		if v.UuidValue == nil {
			return nil, nil
		}
		u, err := uuid.Parse(v.UuidValue.Value)
		if err != nil {
			return nil, fmt.Errorf("invalid uuid %q: %w", v.UuidValue.Value, err)
		}
		return bson.Binary{Subtype: bson.TypeBinaryUUID, Data: u[:]}, nil
	case *mongorpcv1.Value_RegexValue:
		if v.RegexValue == nil {
			return nil, nil
		}
		return bson.Regex{Pattern: v.RegexValue.Pattern, Options: v.RegexValue.Options}, nil
	case *mongorpcv1.Value_GeoPointValue:
		if v.GeoPointValue == nil {
			return nil, nil
		}
		// Stored as a GeoJSON point, which 2dsphere indexes understand.
		return bson.M{"type": "Point", "coordinates": bson.A{v.GeoPointValue.Longitude, v.GeoPointValue.Latitude}}, nil
	case *mongorpcv1.Value_MinKeyValue:
		return bson.MinKey{}, nil
	case *mongorpcv1.Value_MaxKeyValue:
		return bson.MaxKey{}, nil
	default:
		return nil, fmt.Errorf("unsupported value type: %T", val.ValueType)
	}
}

// filterToBSON converts a proto Filter to BSON filter.
func filterToBSON(filter *mongorpcv1.Filter) (bson.D, error) {
	if filter == nil {
		return bson.D{}, nil
	}

	// Handle Raw filter (MapValue)
	if raw := filter.GetRaw(); raw != nil {
		result := bson.D{}
		for k, v := range raw.Fields {
			bsonVal, err := valueToBSON(v)
			if err != nil {
				return nil, fmt.Errorf("failed to convert filter field %s: %w", k, err)
			}
			result = append(result, bson.E{Key: k, Value: bsonVal})
		}
		return result, nil
	}

	// Field and composite filters are not converted yet. Treating them as
	// an empty filter would match every document, so that a DeleteMany
	// meant for a few documents would empty the collection.
	if filter.GetFilterType() != nil {
		return nil, fmt.Errorf("%T filters are not supported yet; send a raw filter", filter.GetFilterType())
	}
	return bson.D{}, nil
}
