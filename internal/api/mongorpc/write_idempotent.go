package mongorpc

import (
	"context"

	"go.mongodb.org/mongo-driver/v2/bson"
	"google.golang.org/protobuf/proto"

	mongorpcv1 "github.com/mongorpc/mongorpc/gen/mongorpc/v1"
)

// The public write RPCs run through runIdempotent, so a request with an
// idempotency_key is applied at most once per caller and key.

// keep stores a response as is.
func keep[T proto.Message](r T) T { return r }

// CreateDocument creates a new document.
func (s *Server) CreateDocument(ctx context.Context, req *mongorpcv1.CreateDocumentRequest) (*mongorpcv1.CreateDocumentResponse, error) {
	resp, replayed, err := runIdempotent(ctx, s, "CreateDocument", req,
		func() *mongorpcv1.CreateDocumentResponse { return &mongorpcv1.CreateDocumentResponse{} },
		func(r *mongorpcv1.CreateDocumentResponse) *mongorpcv1.CreateDocumentResponse {
			// Keep only the id; the document is the request's own.
			return &mongorpcv1.CreateDocumentResponse{
				Document:    &mongorpcv1.Document{Id: r.GetDocument().GetId()},
				WriteResult: r.GetWriteResult(),
			}
		},
		func(ctx context.Context) (*mongorpcv1.CreateDocumentResponse, error) {
			return s.createDocument(ctx, req)
		},
	)
	if err != nil || !replayed {
		return resp, err
	}
	doc, _ := proto.Clone(req.GetDocument()).(*mongorpcv1.Document)
	if doc == nil {
		doc = &mongorpcv1.Document{}
	}
	if doc.Fields == nil {
		doc.Fields = map[string]*mongorpcv1.Value{}
	}
	if id := resp.GetDocument().GetId(); id != nil {
		doc.Fields["_id"] = &mongorpcv1.Value{ValueType: &mongorpcv1.Value_ObjectIdValue{ObjectIdValue: id}}
		doc.Id = id
	}
	resp.Document = doc
	return resp, nil
}

// UpdateDocument updates an existing document.
func (s *Server) UpdateDocument(ctx context.Context, req *mongorpcv1.UpdateDocumentRequest) (*mongorpcv1.UpdateDocumentResponse, error) {
	resp, replayed, err := runIdempotent(ctx, s, "UpdateDocument", req,
		func() *mongorpcv1.UpdateDocumentResponse { return &mongorpcv1.UpdateDocumentResponse{} },
		func(r *mongorpcv1.UpdateDocumentResponse) *mongorpcv1.UpdateDocumentResponse {
			return &mongorpcv1.UpdateDocumentResponse{WriteResult: r.GetWriteResult()}
		},
		func(ctx context.Context) (*mongorpcv1.UpdateDocumentResponse, error) {
			return s.updateDocument(ctx, req)
		},
	)
	if err != nil || !replayed || !req.ReturnDocument {
		return resp, err
	}
	// Return the document as it is now.
	if oid, err := bson.ObjectIDFromHex(req.GetId().GetHex()); err == nil {
		var current bson.M
		coll := s.db.Client().Database(req.Database).Collection(req.Collection)
		if coll.FindOne(ctx, bson.D{{Key: "_id", Value: oid}}).Decode(&current) == nil {
			resp.Document, _ = bsonToDocument(current)
		}
	}
	return resp, nil
}

// DeleteDocument deletes a document by ID.
func (s *Server) DeleteDocument(ctx context.Context, req *mongorpcv1.DeleteDocumentRequest) (*mongorpcv1.DeleteDocumentResponse, error) {
	resp, _, err := runIdempotent(ctx, s, "DeleteDocument", req,
		func() *mongorpcv1.DeleteDocumentResponse { return &mongorpcv1.DeleteDocumentResponse{} },
		keep[*mongorpcv1.DeleteDocumentResponse],
		func(ctx context.Context) (*mongorpcv1.DeleteDocumentResponse, error) {
			return s.deleteDocument(ctx, req)
		},
	)
	return resp, err
}

// InsertMany inserts multiple documents.
func (s *Server) InsertMany(ctx context.Context, req *mongorpcv1.InsertManyRequest) (*mongorpcv1.InsertManyResponse, error) {
	resp, _, err := runIdempotent(ctx, s, "InsertMany", req,
		func() *mongorpcv1.InsertManyResponse { return &mongorpcv1.InsertManyResponse{} },
		keep[*mongorpcv1.InsertManyResponse],
		func(ctx context.Context) (*mongorpcv1.InsertManyResponse, error) { return s.insertMany(ctx, req) },
	)
	return resp, err
}

// UpdateMany updates multiple documents.
func (s *Server) UpdateMany(ctx context.Context, req *mongorpcv1.UpdateManyRequest) (*mongorpcv1.UpdateManyResponse, error) {
	resp, _, err := runIdempotent(ctx, s, "UpdateMany", req,
		func() *mongorpcv1.UpdateManyResponse { return &mongorpcv1.UpdateManyResponse{} },
		keep[*mongorpcv1.UpdateManyResponse],
		func(ctx context.Context) (*mongorpcv1.UpdateManyResponse, error) { return s.updateMany(ctx, req) },
	)
	return resp, err
}

// DeleteMany deletes multiple documents.
func (s *Server) DeleteMany(ctx context.Context, req *mongorpcv1.DeleteManyRequest) (*mongorpcv1.DeleteManyResponse, error) {
	resp, _, err := runIdempotent(ctx, s, "DeleteMany", req,
		func() *mongorpcv1.DeleteManyResponse { return &mongorpcv1.DeleteManyResponse{} },
		keep[*mongorpcv1.DeleteManyResponse],
		func(ctx context.Context) (*mongorpcv1.DeleteManyResponse, error) { return s.deleteMany(ctx, req) },
	)
	return resp, err
}
