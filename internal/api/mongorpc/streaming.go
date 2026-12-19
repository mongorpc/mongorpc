// Package mongorpc provides streaming RPC implementations.
package mongorpc

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"math"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	mongorpcv1 "github.com/mongorpc/mongorpc/gen/mongorpc/v1"
	"github.com/mongorpc/mongorpc/internal/auth"
)

// Aggregate runs an aggregation pipeline with streaming results.
func (s *Server) Aggregate(req *mongorpcv1.AggregateRequest, stream mongorpcv1.MongoRPC_AggregateServer) error {
	if req.Pipeline == nil {
		return status.Error(codes.InvalidArgument, "pipeline is required")
	}
	if req.Pipeline.Database == "" || req.Pipeline.Collection == "" {
		return status.Error(codes.InvalidArgument, "database and collection are required")
	}

	ctx := stream.Context()
	slog.Debug("Aggregate", "database", req.Pipeline.Database, "collection", req.Pipeline.Collection)

	// Get collection
	coll := s.db.Client().Database(req.Pipeline.Database).Collection(req.Pipeline.Collection)

	// Convert pipeline stages to BSON
	pipeline, err := aggregationPipelineToBSON(req.Pipeline.Stages)
	if err != nil {
		return status.Errorf(codes.InvalidArgument, "invalid pipeline: %v", err)
	}

	// Build options
	opts := options.Aggregate()
	if req.Pipeline.Options != nil {
		if req.Pipeline.Options.AllowDiskUse {
			opts.SetAllowDiskUse(true)
		}
		if req.Pipeline.Options.BatchSize > 0 {
			opts.SetBatchSize(req.Pipeline.Options.BatchSize)
		}
	}

	// Execute aggregation
	cursor, err := coll.Aggregate(ctx, pipeline, opts)
	if err != nil {
		return status.Errorf(codes.Internal, "failed to execute aggregation: %v", err)
	}
	defer cursor.Close(ctx)

	// Stream results
	for cursor.Next(ctx) {
		var result bson.M
		if err := cursor.Decode(&result); err != nil {
			return status.Errorf(codes.Internal, "failed to decode result: %v", err)
		}

		doc, err := bsonToDocument(result)
		if err != nil {
			return status.Errorf(codes.Internal, "failed to convert result: %v", err)
		}

		if err := stream.Send(&mongorpcv1.AggregateResponse{Document: doc}); err != nil {
			return status.Errorf(codes.Internal, "failed to send result: %v", err)
		}
	}

	if err := cursor.Err(); err != nil {
		return status.Errorf(codes.Internal, "cursor error: %v", err)
	}

	return nil
}

// RunQuery runs a query with streaming results.
func (s *Server) RunQuery(req *mongorpcv1.RunQueryRequest, stream mongorpcv1.MongoRPC_RunQueryServer) error {
	if req.Query == nil {
		return status.Error(codes.InvalidArgument, "query is required")
	}
	if req.Query.Database == "" || req.Query.Collection == "" {
		return status.Error(codes.InvalidArgument, "database and collection are required")
	}

	ctx := stream.Context()
	slog.Debug("RunQuery", "database", req.Query.Database, "collection", req.Query.Collection)

	// Get collection
	coll := s.db.Client().Database(req.Query.Database).Collection(req.Query.Collection)

	// Build filter
	filter := bson.D{}
	if req.Query.Filter != nil {
		var err error
		filter, err = filterToBSON(req.Query.Filter)
		if err != nil {
			return status.Errorf(codes.InvalidArgument, "invalid filter: %v", err)
		}
	}

	// Build options
	findOpts := options.Find()
	if req.Query.Limit != nil {
		findOpts.SetLimit(req.Query.Limit.Value)
	}
	if req.Query.Skip > 0 {
		findOpts.SetSkip(req.Query.Skip)
	}
	if req.BatchSize > 0 {
		findOpts.SetBatchSize(req.BatchSize)
	}

	// Handle sort
	if len(req.Query.Sort) > 0 {
		sortDoc := bson.D{}
		for _, sort := range req.Query.Sort {
			direction := 1
			if sort.Direction == mongorpcv1.SortDirection_DESCENDING {
				direction = -1
			}
			sortDoc = append(sortDoc, bson.E{Key: sort.Field, Value: direction})
		}
		findOpts.SetSort(sortDoc)
	}

	// Execute query
	cursor, err := coll.Find(ctx, filter, findOpts)
	if err != nil {
		return status.Errorf(codes.Internal, "failed to execute query: %v", err)
	}
	defer cursor.Close(ctx)

	canRead := s.docReadCheck(ctx, req.Query.Database, req.Query.Collection)

	// Stream results
	for cursor.Next(ctx) {
		result, err := decodeDoc(cursor.Current)
		if err != nil {
			return status.Errorf(codes.Internal, "failed to decode document: %v", err)
		}
		if !canRead(result) {
			continue
		}

		doc, err := bsonToDocument(result)
		if err != nil {
			return status.Errorf(codes.Internal, "failed to convert document: %v", err)
		}

		if err := stream.Send(&mongorpcv1.RunQueryResponse{Document: doc}); err != nil {
			return status.Errorf(codes.Internal, "failed to send document: %v", err)
		}
	}

	if err := cursor.Err(); err != nil {
		return status.Errorf(codes.Internal, "cursor error: %v", err)
	}

	return nil
}

// Watch watches a collection for changes (change streams).
//
// The stream is resumable: the first response carries no event and the
// stream's starting resume token, every event carries its own token, and an
// event-less heartbeat with the latest post-batch token is sent whenever no
// response has gone out for the heartbeat interval (including while events
// are being dropped by rules). A client that reconnects with resume_after set
// to the last token it saw receives every change it missed. If that point has
// fallen off the oplog the stream fails with codes.OutOfRange, which tells the
// client to re-read its data before watching again.
func (s *Server) Watch(req *mongorpcv1.WatchRequest, stream mongorpcv1.MongoRPC_WatchServer) error {
	if req.Database == "" || req.Collection == "" {
		return status.Error(codes.InvalidArgument, "database and collection are required")
	}

	ctx := stream.Context()
	principal := auth.FromContext(ctx)
	bypassRules := s.isAdmin(ctx)
	ruled := s.rules != nil && !bypassRules
	slog.Debug("Watch", "database", req.Database, "collection", req.Collection)

	coll := s.db.Client().Database(req.Database).Collection(req.Collection)

	// Without a rules engine there is nothing a pipeline could get around.
	pipeline, err := watchPipeline(req.Pipeline, !ruled)
	if err != nil {
		return err
	}

	opts, err := changeStreamOptions(req.Options)
	if err != nil {
		return err
	}
	clientPreImages := wantsPreImages(req.Options)
	if ruled {
		// Read rules need the deleted document to decide who sees a delete.
		s.ensurePreImages(ctx, req.Database, req.Collection)
		if !clientPreImages {
			opts.SetFullDocumentBeforeChange(options.WhenAvailable)
		}
	}

	changeStream, err := coll.Watch(ctx, pipeline, opts)
	if err != nil && ruled && !clientPreImages && isUnknownFieldError(err) {
		// MongoDB before 6.0 has no pre-images; watch without them.
		opts.SetFullDocumentBeforeChange(options.Off)
		changeStream, err = coll.Watch(ctx, pipeline, opts)
	}
	if err != nil {
		return changeStreamError("failed to start change stream", err)
	}
	defer func() {
		// The stream is done either way; a close error has nobody to report to.
		_ = changeStream.Close(context.WithoutCancel(ctx))
	}()

	seen := newSeenIDs(maxSeenIDs)

	heartbeat := s.watchHeartbeatInterval()
	lastSent := time.Now()

	sendToken := func() error {
		token := changeStream.ResumeToken()
		if token == nil {
			return nil
		}
		lastSent = time.Now()
		if err := stream.Send(&mongorpcv1.WatchResponse{ResumeToken: token}); err != nil {
			return status.Errorf(codes.Unavailable, "failed to send resume token: %v", err)
		}
		return nil
	}

	// Give the client a resume point before any change happens.
	if err := sendToken(); err != nil {
		return err
	}

	for {
		if !changeStream.TryNext(ctx) {
			if err := changeStream.Err(); err != nil {
				if ctx.Err() != nil {
					return nil // client went away
				}
				return changeStreamError("change stream error", err)
			}
			if ctx.Err() != nil {
				return nil
			}
			if time.Since(lastSent) >= heartbeat {
				if err := sendToken(); err != nil {
					return err
				}
			}
			continue
		}

		change, err := decodeChange(changeStream.Current)
		if err != nil {
			return status.Errorf(codes.Internal, "failed to decode change: %v", err)
		}

		if ruled && !s.changeAllowed(ctx, req, principal, change, seen) {
			// Dropped by rules; keep the client's resume point moving anyway.
			if time.Since(lastSent) >= heartbeat {
				if err := sendToken(); err != nil {
					return err
				}
			}
			continue
		}

		if !clientPreImages || (ruled && !s.preImageReadable(ctx, req, principal, change)) {
			// Pre-images go only to clients that asked, and only when the
			// caller may read them: the document may have changed hands.
			delete(change, "fullDocumentBeforeChange")
		}

		resp := &mongorpcv1.WatchResponse{
			Event:       changeToEvent(req.Database, req.Collection, change),
			ResumeToken: changeStream.ResumeToken(),
		}
		lastSent = time.Now()
		if err := stream.Send(resp); err != nil {
			return status.Errorf(codes.Unavailable, "failed to send change: %v", err)
		}
	}
}

// decodeChange decodes a change stream document; see decodeDoc.
func decodeChange(raw bson.Raw) (bson.M, error) {
	return decodeDoc(raw)
}

// decodeDoc decodes a document with every nested document as a bson.M,
// which is what the rules engine and bsonToDocument expect. The driver's
// default decodes nested documents as bson.D.
func decodeDoc(raw bson.Raw) (bson.M, error) {
	dec := bson.NewDecoder(bson.NewDocumentReader(bytes.NewReader(raw)))
	dec.DefaultDocumentM()
	var change bson.M
	if err := dec.Decode(&change); err != nil {
		return nil, err
	}
	return change, nil
}

// watchPipeline converts a Watch pipeline. Callers that are subject to rules
// may only filter with $match: any other stage could reshape fullDocument
// before the rules see it.
func watchPipeline(stages []*mongorpcv1.PipelineStage, trusted bool) (bson.A, error) {
	pipeline := bson.A{}
	for _, stage := range stages {
		if !trusted && !isMatchStage(stage) {
			return nil, status.Error(codes.InvalidArgument, "watch pipelines may only contain $match stages")
		}
		stageDoc, err := pipelineStageToBSON(stage)
		if err != nil {
			return nil, status.Errorf(codes.InvalidArgument, "invalid pipeline stage: %v", err)
		}
		pipeline = append(pipeline, stageDoc)
	}
	return pipeline, nil
}

// isMatchStage reports whether a stage is a $match, either typed or as a raw
// stage whose only key is "$match" (which is how the Go SDK sends it).
func isMatchStage(stage *mongorpcv1.PipelineStage) bool {
	switch st := stage.GetStageType().(type) {
	case *mongorpcv1.PipelineStage_Match:
		return true
	case *mongorpcv1.PipelineStage_Raw:
		fields := st.Raw.GetFields()
		_, ok := fields["$match"]
		return ok && len(fields) == 1
	}
	return false
}

// maxTimestampNanos is the largest nanos a google.protobuf.Timestamp allows.
const maxTimestampNanos = 999_999_999

// changeStreamOptions builds driver options from the request. fullDocument is
// always updateLookup so rules can see the document behind every update.
// fullDocumentBeforeChange follows the client's choice; Watch also asks for
// pre-images when rules apply.
func changeStreamOptions(o *mongorpcv1.ChangeStreamOptions) (*options.ChangeStreamOptionsBuilder, error) {
	opts := options.ChangeStream().SetFullDocument(options.UpdateLookup)
	if o == nil {
		return opts, nil
	}
	switch o.FullDocumentBeforeChange {
	case mongorpcv1.FullDocumentBeforeChange_WHEN_AVAILABLE_BEFORE:
		opts.SetFullDocumentBeforeChange(options.WhenAvailable)
	case mongorpcv1.FullDocumentBeforeChange_REQUIRED_BEFORE:
		opts.SetFullDocumentBeforeChange(options.Required)
	}
	if o.BatchSize > 0 {
		opts.SetBatchSize(o.BatchSize)
	}
	if o.MaxAwaitTimeMs > 0 {
		// The stream polls with getMore; keep a floor so a tiny value
		// cannot turn the loop into a busy poll of the server.
		opts.SetMaxAwaitTime(max(time.Duration(o.MaxAwaitTimeMs)*time.Millisecond, minMaxAwaitTime))
	}

	starts := 0
	if len(o.ResumeAfter) > 0 {
		token, err := resumeToken(o.ResumeAfter, "resume_after")
		if err != nil {
			return nil, err
		}
		opts.SetResumeAfter(token)
		starts++
	}
	if len(o.StartAfter) > 0 {
		token, err := resumeToken(o.StartAfter, "start_after")
		if err != nil {
			return nil, err
		}
		opts.SetStartAfter(token)
		starts++
	}
	if t := o.StartAtOperationTime; t != nil {
		secs, inc := t.GetSeconds(), t.GetNanos()
		if secs < 0 || secs > math.MaxUint32 || inc < 0 {
			return nil, status.Error(codes.InvalidArgument, "start_at_operation_time is out of range")
		}
		opts.SetStartAtOperationTime(&bson.Timestamp{T: uint32(secs), I: uint32(inc)})
		starts++
	}
	if starts > 1 {
		return nil, status.Error(codes.InvalidArgument, "set at most one of resume_after, start_after and start_at_operation_time")
	}
	return opts, nil
}

// minMaxAwaitTime is the shortest getMore wait a client may ask for.
const minMaxAwaitTime = 100 * time.Millisecond

// resumeToken validates a client-supplied token, which is the BSON document
// the server sent in WatchResponse.resume_token.
func resumeToken(b []byte, field string) (bson.Raw, error) {
	token := bson.Raw(b)
	if err := token.Validate(); err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid %s token: %v", field, err)
	}
	return token, nil
}

// MongoDB error codes that mean a change stream cannot continue from the
// requested point.
var resumeLostCodes = []int{
	260, // InvalidResumeToken
	280, // ChangeStreamFatalError
	286, // ChangeStreamHistoryLost
}

// changeStreamError maps a change stream failure to a gRPC status. A lost
// resume point becomes OutOfRange so clients know to resync instead of retry.
func changeStreamError(msg string, err error) error {
	var se mongo.ServerError
	if errors.As(err, &se) {
		for _, code := range resumeLostCodes {
			if se.HasErrorCode(code) {
				return status.Errorf(codes.OutOfRange, "resume point no longer available; resync required: %v", err)
			}
		}
	}
	return status.Errorf(codes.Internal, "%s: %v", msg, err)
}

// changeAllowed evaluates the collection's read rule against a change event.
//
// Inserts, updates and replaces are checked against fullDocument. A delete
// has no fullDocument, so it is checked against the deleted document's
// pre-image when MongoDB recorded one (the collection has
// changeStreamPreAndPostImages enabled). Without a pre-image, a delete is
// allowed when this stream already sent the caller a change to that
// document, and otherwise checked against a document holding only its _id,
// which passes only rules that read no other field.
func (s *Server) changeAllowed(ctx context.Context, req *mongorpcv1.WatchRequest, principal *auth.Principal, change bson.M, seen *seenIDs) bool {
	key := documentKeyString(change)

	if opType, _ := change["operationType"].(string); opType == "delete" {
		if pre, ok := change["fullDocumentBeforeChange"].(bson.M); ok {
			return s.ruleAllowsRead(ctx, req.Database, req.Collection, principal, pre)
		}
		if key != "" && seen.has(key) {
			return true
		}
		resource := map[string]interface{}{}
		if docKey, ok := change["documentKey"].(bson.M); ok {
			if id, ok := docKey["_id"]; ok {
				resource["_id"] = id
			}
		}
		return s.ruleAllowsRead(ctx, req.Database, req.Collection, principal, resource)
	}

	var resource map[string]interface{}
	if fullDoc, ok := change["fullDocument"].(bson.M); ok {
		resource = fullDoc
	}
	allowed := s.ruleAllowsRead(ctx, req.Database, req.Collection, principal, resource)
	if allowed && key != "" {
		seen.add(key)
	}
	return allowed
}

// preImageReadable reports whether the caller may read the event's
// pre-image, if it has one.
func (s *Server) preImageReadable(ctx context.Context, req *mongorpcv1.WatchRequest, principal *auth.Principal, change bson.M) bool {
	pre, ok := change["fullDocumentBeforeChange"].(bson.M)
	if !ok {
		return true
	}
	return s.ruleAllowsRead(ctx, req.Database, req.Collection, principal, pre)
}

// wantsPreImages reports whether the client asked for pre-images.
func wantsPreImages(o *mongorpcv1.ChangeStreamOptions) bool {
	switch o.GetFullDocumentBeforeChange() {
	case mongorpcv1.FullDocumentBeforeChange_WHEN_AVAILABLE_BEFORE, mongorpcv1.FullDocumentBeforeChange_REQUIRED_BEFORE:
		return true
	}
	return false
}

// isUnknownFieldError reports whether MongoDB rejected a change stream
// option it does not know (fullDocumentBeforeChange before 6.0).
func isUnknownFieldError(err error) bool {
	var se mongo.ServerError
	return errors.As(err, &se) && se.HasErrorCode(40415) // IDLUnknownField
}

// documentKeyString returns the changed document's _id as a string, or ""
// when the event has none.
func documentKeyString(change bson.M) string {
	docKey, ok := change["documentKey"].(bson.M)
	if !ok {
		return ""
	}
	switch id := docKey["_id"].(type) {
	case nil:
		return ""
	case bson.ObjectID:
		return "oid:" + id.Hex()
	case string:
		return "str:" + id
	default:
		b, err := bson.Marshal(bson.M{"_id": id})
		if err != nil {
			return ""
		}
		return "bson:" + string(b)
	}
}

// maxSeenIDs bounds how many document ids one Watch stream remembers.
const maxSeenIDs = 10_000

// seenIDs remembers, per stream, the documents whose changes were sent to
// the caller, so a later delete of one of them reaches the caller even
// without a pre-image. When full it forgets the oldest id.
type seenIDs struct {
	limit int
	ids   map[string]struct{}
	order []string
}

func newSeenIDs(limit int) *seenIDs {
	return &seenIDs{limit: limit, ids: make(map[string]struct{})}
}

func (s *seenIDs) has(id string) bool {
	_, ok := s.ids[id]
	return ok
}

func (s *seenIDs) add(id string) {
	if s.has(id) {
		return
	}
	if len(s.order) >= s.limit {
		delete(s.ids, s.order[0])
		s.order = s.order[1:]
	}
	s.ids[id] = struct{}{}
	s.order = append(s.order, id)
}

// changeToEvent converts a decoded change stream document to a ChangeEvent.
func changeToEvent(database, collection string, change bson.M) *mongorpcv1.ChangeEvent {
	event := &mongorpcv1.ChangeEvent{
		Database:   database,
		Collection: collection,
	}

	switch change["operationType"] {
	case "insert":
		event.OperationType = mongorpcv1.ChangeEventType_INSERT
	case "update":
		event.OperationType = mongorpcv1.ChangeEventType_UPDATE
	case "replace":
		event.OperationType = mongorpcv1.ChangeEventType_REPLACE
	case "delete":
		event.OperationType = mongorpcv1.ChangeEventType_DELETE
	case "drop":
		event.OperationType = mongorpcv1.ChangeEventType_DROP
	case "invalidate":
		event.OperationType = mongorpcv1.ChangeEventType_INVALIDATE
	}

	if fullDoc, ok := change["fullDocument"].(bson.M); ok {
		doc, _ := bsonToDocument(fullDoc)
		event.FullDocument = doc
	}
	if pre, ok := change["fullDocumentBeforeChange"].(bson.M); ok {
		doc, _ := bsonToDocument(pre)
		event.FullDocumentBeforeChange = doc
	}

	if docKey, ok := change["documentKey"].(bson.M); ok {
		if id, ok := docKey["_id"].(bson.ObjectID); ok {
			event.DocumentKey = &mongorpcv1.ObjectId{Hex: id.Hex()}
		}
	}

	// cluster_time carries the oplog timestamp: seconds, with the increment
	// in nanos, so it can be passed back as start_at_operation_time. It is
	// left off when the increment is outside the valid protobuf nanos range.
	if ts, ok := change["clusterTime"].(bson.Timestamp); ok && ts.I <= maxTimestampNanos {
		event.ClusterTime = &timestamppb.Timestamp{Seconds: int64(ts.T), Nanos: int32(ts.I)}
	}

	return event
}

// BatchGetDocuments gets multiple documents by ID with streaming.
func (s *Server) BatchGetDocuments(req *mongorpcv1.BatchGetDocumentsRequest, stream mongorpcv1.MongoRPC_BatchGetDocumentsServer) error {
	if req.Database == "" || req.Collection == "" {
		return status.Error(codes.InvalidArgument, "database and collection are required")
	}
	if len(req.Ids) == 0 {
		return status.Error(codes.InvalidArgument, "at least one id is required")
	}

	ctx := stream.Context()
	slog.Debug("BatchGetDocuments", "database", req.Database, "collection", req.Collection, "count", len(req.Ids))

	// Get collection
	coll := s.db.Client().Database(req.Database).Collection(req.Collection)

	canRead := s.docReadCheck(ctx, req.Database, req.Collection)

	// Process each ID
	for _, id := range req.Ids {
		if id == nil || id.Hex == "" {
			continue
		}

		objectID, err := bson.ObjectIDFromHex(id.Hex)
		if err != nil {
			// Send as missing
			if err := stream.Send(&mongorpcv1.BatchGetDocumentsResponse{
				Result: &mongorpcv1.BatchGetDocumentsResponse_Missing{Missing: id},
			}); err != nil {
				return status.Errorf(codes.Internal, "failed to send response: %v", err)
			}
			continue
		}

		filter := bson.D{{Key: "_id", Value: objectID}}
		var result bson.M
		raw, err := coll.FindOne(ctx, filter).Raw()
		if err == nil {
			result, err = decodeDoc(raw)
		}
		if err == nil && !canRead(result) {
			// Unreadable documents are reported like missing ones.
			err = errNotReadable
		}
		if err != nil {
			// Send as missing
			if err := stream.Send(&mongorpcv1.BatchGetDocumentsResponse{
				Result: &mongorpcv1.BatchGetDocumentsResponse_Missing{Missing: id},
			}); err != nil {
				return status.Errorf(codes.Internal, "failed to send response: %v", err)
			}
			continue
		}

		doc, err := bsonToDocument(result)
		if err != nil {
			continue
		}

		if err := stream.Send(&mongorpcv1.BatchGetDocumentsResponse{
			Result: &mongorpcv1.BatchGetDocumentsResponse_Found{Found: doc},
		}); err != nil {
			return status.Errorf(codes.Internal, "failed to send response: %v", err)
		}
	}

	return nil
}

// aggregationPipelineToBSON converts pipeline stages to BSON array.
func aggregationPipelineToBSON(stages []*mongorpcv1.PipelineStage) (bson.A, error) {
	pipeline := make(bson.A, 0, len(stages))

	for _, stage := range stages {
		stageDoc, err := pipelineStageToBSON(stage)
		if err != nil {
			return nil, err
		}
		pipeline = append(pipeline, stageDoc)
	}

	return pipeline, nil
}

// pipelineStageToBSON converts a single pipeline stage to BSON.
func pipelineStageToBSON(stage *mongorpcv1.PipelineStage) (bson.D, error) {
	if stage == nil {
		return bson.D{}, nil
	}

	switch s := stage.StageType.(type) {
	case *mongorpcv1.PipelineStage_Match:
		filter, err := filterToBSON(s.Match.Filter)
		if err != nil {
			return nil, err
		}
		return bson.D{{Key: "$match", Value: filter}}, nil

	case *mongorpcv1.PipelineStage_Limit:
		return bson.D{{Key: "$limit", Value: s.Limit.Limit}}, nil

	case *mongorpcv1.PipelineStage_Skip:
		return bson.D{{Key: "$skip", Value: s.Skip.Skip}}, nil

	case *mongorpcv1.PipelineStage_Sort:
		sortDoc := bson.D{}
		for _, order := range s.Sort.Sort {
			direction := 1
			if order.Direction == mongorpcv1.SortDirection_DESCENDING {
				direction = -1
			}
			sortDoc = append(sortDoc, bson.E{Key: order.Field, Value: direction})
		}
		return bson.D{{Key: "$sort", Value: sortDoc}}, nil

	case *mongorpcv1.PipelineStage_Count:
		return bson.D{{Key: "$count", Value: s.Count.Field}}, nil

	case *mongorpcv1.PipelineStage_Sample:
		return bson.D{{Key: "$sample", Value: bson.D{{Key: "size", Value: s.Sample.Size}}}}, nil

	case *mongorpcv1.PipelineStage_Unwind:
		return bson.D{{Key: "$unwind", Value: s.Unwind.Path}}, nil

	case *mongorpcv1.PipelineStage_Group:
		groupDoc := bson.D{}
		if s.Group.Id != nil {
			idVal, err := aggregationExpressionToBSON(s.Group.Id)
			if err != nil {
				return nil, err
			}
			groupDoc = append(groupDoc, bson.E{Key: "_id", Value: idVal})
		} else {
			groupDoc = append(groupDoc, bson.E{Key: "_id", Value: nil})
		}
		for field, acc := range s.Group.Accumulators {
			accVal, err := accumulatorToBSON(acc)
			if err != nil {
				return nil, err
			}
			groupDoc = append(groupDoc, bson.E{Key: field, Value: accVal})
		}
		return bson.D{{Key: "$group", Value: groupDoc}}, nil

	case *mongorpcv1.PipelineStage_Project:
		projectDoc := bson.D{}
		for field, spec := range s.Project.Fields {
			if spec.GetInclude() {
				projectDoc = append(projectDoc, bson.E{Key: field, Value: 1})
			} else if spec.GetExpression() != nil {
				exprVal, err := aggregationExpressionToBSON(spec.GetExpression())
				if err != nil {
					return nil, err
				}
				projectDoc = append(projectDoc, bson.E{Key: field, Value: exprVal})
			} else if spec.GetLiteral() != nil {
				litVal, err := valueToBSON(spec.GetLiteral())
				if err != nil {
					return nil, err
				}
				projectDoc = append(projectDoc, bson.E{Key: field, Value: litVal})
			}
		}
		return bson.D{{Key: "$project", Value: projectDoc}}, nil

	case *mongorpcv1.PipelineStage_Lookup:
		lookupDoc := bson.D{
			{Key: "from", Value: s.Lookup.From},
			{Key: "localField", Value: s.Lookup.LocalField},
			{Key: "foreignField", Value: s.Lookup.ForeignField},
			{Key: "as", Value: s.Lookup.As},
		}
		return bson.D{{Key: "$lookup", Value: lookupDoc}}, nil

	case *mongorpcv1.PipelineStage_AddFields:
		addFieldsDoc := bson.D{}
		for field, expr := range s.AddFields.Fields {
			exprVal, err := aggregationExpressionToBSON(expr)
			if err != nil {
				return nil, err
			}
			addFieldsDoc = append(addFieldsDoc, bson.E{Key: field, Value: exprVal})
		}
		return bson.D{{Key: "$addFields", Value: addFieldsDoc}}, nil

	case *mongorpcv1.PipelineStage_ReplaceRoot:
		newRootVal, err := aggregationExpressionToBSON(s.ReplaceRoot.NewRoot)
		if err != nil {
			return nil, err
		}
		return bson.D{{Key: "$replaceRoot", Value: bson.D{{Key: "newRoot", Value: newRootVal}}}}, nil

	case *mongorpcv1.PipelineStage_Bucket:
		bucketDoc := bson.D{}
		if s.Bucket.GroupBy != nil {
			groupByVal, err := aggregationExpressionToBSON(s.Bucket.GroupBy)
			if err != nil {
				return nil, err
			}
			bucketDoc = append(bucketDoc, bson.E{Key: "groupBy", Value: groupByVal})
		}
		if len(s.Bucket.Boundaries) > 0 {
			boundaries := make(bson.A, len(s.Bucket.Boundaries))
			for i, b := range s.Bucket.Boundaries {
				bVal, err := valueToBSON(b)
				if err != nil {
					return nil, err
				}
				boundaries[i] = bVal
			}
			bucketDoc = append(bucketDoc, bson.E{Key: "boundaries", Value: boundaries})
		}
		if s.Bucket.Default != nil {
			defVal, err := valueToBSON(s.Bucket.Default)
			if err != nil {
				return nil, err
			}
			bucketDoc = append(bucketDoc, bson.E{Key: "default", Value: defVal})
		}
		return bson.D{{Key: "$bucket", Value: bucketDoc}}, nil

	case *mongorpcv1.PipelineStage_Out:
		return bson.D{{Key: "$out", Value: s.Out.Collection}}, nil

	case *mongorpcv1.PipelineStage_Merge:
		mergeDoc := bson.D{
			{Key: "into", Value: s.Merge.IntoCollection},
		}
		if len(s.Merge.On) > 0 {
			mergeDoc = append(mergeDoc, bson.E{Key: "on", Value: s.Merge.On})
		}
		return bson.D{{Key: "$merge", Value: mergeDoc}}, nil

	case *mongorpcv1.PipelineStage_Raw:
		// Raw BSON stage
		rawDoc := bson.D{}
		for k, v := range s.Raw.Fields {
			bsonVal, err := valueToBSON(v)
			if err != nil {
				return nil, err
			}
			rawDoc = append(rawDoc, bson.E{Key: k, Value: bsonVal})
		}
		return rawDoc, nil

	default:
		return bson.D{}, nil
	}
}

// aggregationExpressionToBSON converts an AggregationExpression to BSON.
func aggregationExpressionToBSON(expr *mongorpcv1.AggregationExpression) (interface{}, error) {
	if expr == nil {
		return nil, nil
	}

	// Check which type of expression is set
	if fieldRef := expr.GetFieldRef(); fieldRef != "" {
		return "$" + fieldRef, nil
	}
	if literal := expr.GetLiteral(); literal != nil {
		return valueToBSON(literal)
	}
	if variable := expr.GetVariable(); variable != "" {
		return "$$" + variable, nil
	}
	if op := expr.GetOperator(); op != nil {
		return operatorExpressionToBSON(op)
	}

	return nil, nil
}

// operatorExpressionToBSON converts an OperatorExpression to BSON.
func operatorExpressionToBSON(op *mongorpcv1.OperatorExpression) (bson.D, error) {
	if op == nil {
		return bson.D{}, nil
	}

	args := make(bson.A, len(op.Args))
	for i, arg := range op.Args {
		argVal, err := aggregationExpressionToBSON(arg)
		if err != nil {
			return nil, err
		}
		args[i] = argVal
	}

	return bson.D{{Key: "$" + op.Op, Value: args}}, nil
}

// accumulatorToBSON converts an Accumulator to BSON.
func accumulatorToBSON(acc *mongorpcv1.Accumulator) (bson.D, error) {
	if acc == nil {
		return bson.D{}, nil
	}

	var operator string
	switch acc.Type {
	case mongorpcv1.Accumulator_SUM:
		operator = "$sum"
	case mongorpcv1.Accumulator_AVG:
		operator = "$avg"
	case mongorpcv1.Accumulator_MIN:
		operator = "$min"
	case mongorpcv1.Accumulator_MAX:
		operator = "$max"
	case mongorpcv1.Accumulator_FIRST:
		operator = "$first"
	case mongorpcv1.Accumulator_LAST:
		operator = "$last"
	case mongorpcv1.Accumulator_PUSH:
		operator = "$push"
	case mongorpcv1.Accumulator_ADD_TO_SET:
		operator = "$addToSet"
	case mongorpcv1.Accumulator_COUNT:
		return bson.D{{Key: "$count", Value: bson.D{}}}, nil
	default:
		operator = "$sum"
	}

	exprVal, err := aggregationExpressionToBSON(acc.Expression)
	if err != nil {
		return nil, err
	}

	return bson.D{{Key: operator, Value: exprVal}}, nil
}
