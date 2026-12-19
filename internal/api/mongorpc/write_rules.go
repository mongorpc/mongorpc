package mongorpc

import (
	"context"
	"errors"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/mongorpc/mongorpc/internal/auth"
	"github.com/mongorpc/mongorpc/internal/rules"
)

// Update and delete rules that read `existing` are checked here, against
// each stored document, because the rules interceptor has no document to
// decide them on. Each write is made with a filter that matches the
// document only while it is exactly as it was when the rule was checked, so
// a concurrent change cannot slip between the check and the write: the
// document is re-read and checked again instead.

const (
	// maxRuleCheckedWrites caps how many documents one UpdateMany or
	// DeleteMany may touch when its rule reads `existing`.
	maxRuleCheckedWrites = 1000
	// maxRuleWriteAttempts bounds the re-reads of a document that keeps
	// changing between its check and its write.
	maxRuleWriteAttempts = 5
	// insertOnlyField is a field no document has. Adding `{field: {$in: []}}`
	// to an upsert's filter makes it match nothing, so the upsert always
	// inserts, and fails with a duplicate key if the _id was taken meanwhile.
	insertOnlyField = "__mongorpc_insert_only"
)

var (
	errWriteDenied  = status.Error(codes.PermissionDenied, "access denied")
	errWriteChanged = status.Error(codes.Aborted, "the document kept changing while its rule was checked; retry")
)

// docWriteRule checks an update or delete rule that reads `existing`.
type docWriteRule struct {
	s          *Server
	op         rules.Operation
	database   string
	collection string
	principal  *auth.Principal
	incoming   map[string]interface{}
}

// writeRule returns the per-document check for a write, or nil when the
// rules interceptor has already decided the request: no rules, an admin
// caller, or a rule that does not read `existing`.
func (s *Server) writeRule(ctx context.Context, op rules.Operation, database, collection string, incoming map[string]interface{}) *docWriteRule {
	if s.rules == nil || s.isAdmin(ctx) {
		return nil
	}
	if !s.rules.NeedsDocument(&rules.Request{Operation: op, Database: database, Collection: collection}) {
		return nil
	}
	return &docWriteRule{
		s:          s,
		op:         op,
		database:   database,
		collection: collection,
		principal:  auth.FromContext(ctx),
		incoming:   incoming,
	}
}

func (w *docWriteRule) allows(ctx context.Context, doc bson.M) bool {
	return w.s.ruleAllowsDoc(ctx, w.op, w.database, w.collection, w.principal, w.incoming, doc)
}

// unchangedFilter matches a document only while it is byte for byte the
// one that was read.
func unchangedFilter(raw bson.Raw) bson.D {
	return bson.D{
		{Key: "_id", Value: raw.Lookup("_id")},
		{Key: "$expr", Value: bson.D{{Key: "$eq", Value: bson.A{"$$ROOT", bson.D{{Key: "$literal", Value: raw}}}}}},
	}
}

// insertOnly makes an upsert filter match no stored document.
func insertOnly(filter bson.D) bson.D {
	out := make(bson.D, 0, len(filter)+1)
	out = append(out, filter...)
	return append(out, bson.E{Key: insertOnlyField, Value: bson.D{{Key: "$in", Value: bson.A{}}}})
}

// writeFunc writes to the document an unchanged filter selects and returns
// how many documents it matched (0 when the document changed).
type writeFunc func(ctx context.Context, filter bson.D) (int64, error)

// writeOne checks the rule against the first document filter matches and
// writes it while it is unchanged, re-reading it if it changed. found is
// false when no document matches.
func (w *docWriteRule) writeOne(ctx context.Context, coll *mongo.Collection, filter bson.D, write writeFunc) (found bool, err error) {
	for attempt := 0; attempt < maxRuleWriteAttempts; attempt++ {
		raw, err := coll.FindOne(ctx, filter).Raw()
		if errors.Is(err, mongo.ErrNoDocuments) {
			return false, nil
		}
		if err != nil {
			return false, status.Errorf(codes.Internal, "failed to read document: %v", err)
		}
		doc, err := decodeDoc(raw)
		if err != nil {
			return true, status.Errorf(codes.Internal, "failed to decode document: %v", err)
		}
		if !w.allows(ctx, doc) {
			return true, errWriteDenied
		}
		n, err := write(ctx, unchangedFilter(raw))
		if err != nil {
			return true, err
		}
		if n > 0 {
			return true, nil
		}
	}
	return true, errWriteChanged
}

// collect reads every document filter matches and checks the rule against
// each one. One denied document denies the whole write, before anything is
// written.
func (w *docWriteRule) collect(ctx context.Context, coll *mongo.Collection, filter bson.D) ([]bson.Raw, error) {
	cur, err := coll.Find(ctx, filter, options.Find().SetLimit(maxRuleCheckedWrites+1))
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to read documents: %v", err)
	}
	defer func() { _ = cur.Close(ctx) }()

	var docs []bson.Raw
	for cur.Next(ctx) {
		if len(docs) == maxRuleCheckedWrites {
			return nil, status.Errorf(codes.FailedPrecondition,
				"more than %d documents match, and this collection's rule must check each one; narrow the filter", maxRuleCheckedWrites)
		}
		raw := bson.Raw(append([]byte(nil), cur.Current...))
		doc, err := decodeDoc(raw)
		if err != nil {
			return nil, status.Errorf(codes.Internal, "failed to decode document: %v", err)
		}
		if !w.allows(ctx, doc) {
			return nil, errWriteDenied
		}
		docs = append(docs, raw)
	}
	if err := cur.Err(); err != nil {
		return nil, status.Errorf(codes.Internal, "failed to read documents: %v", err)
	}
	return docs, nil
}

// writeEach writes every collected document while it is unchanged. A
// document that changed after it was checked is re-read and checked again
// if it still matches filter, and skipped if it no longer does.
func (w *docWriteRule) writeEach(ctx context.Context, coll *mongo.Collection, filter bson.D, docs []bson.Raw, write writeFunc) (int64, error) {
	var total int64
	for _, raw := range docs {
		n, err := write(ctx, unchangedFilter(raw))
		if err != nil {
			return total, err
		}
		if n == 0 {
			again := bson.D{{Key: "$and", Value: bson.A{filter, bson.D{{Key: "_id", Value: raw.Lookup("_id")}}}}}
			if _, err := w.writeOne(ctx, coll, again, func(ctx context.Context, f bson.D) (int64, error) {
				var err error
				n, err = write(ctx, f)
				return n, err
			}); err != nil {
				return total, err
			}
		}
		total += n
	}
	return total, nil
}

// upsertInsert runs an upsert that found no document as an insert, after
// checking the rule with an empty `existing`. retry is true when a document
// with the same key appeared meanwhile, so the caller should check it as an
// update instead.
func (w *docWriteRule) upsertInsert(ctx context.Context, coll *mongo.Collection, filter bson.D, update interface{}) (res *mongo.UpdateResult, retry bool, err error) {
	if !w.allows(ctx, nil) {
		return nil, false, errWriteDenied
	}
	res, err = coll.UpdateOne(ctx, insertOnly(filter), update, options.UpdateOne().SetUpsert(true))
	if mongo.IsDuplicateKeyError(err) {
		if n, cerr := coll.CountDocuments(ctx, filter, options.Count().SetLimit(1)); cerr == nil && n > 0 {
			return nil, true, nil
		}
	}
	return res, false, err
}

// updateOne is UpdateOne with the rule checked against the document.
func (w *docWriteRule) updateOne(ctx context.Context, coll *mongo.Collection, filter bson.D, update interface{}, upsert bool) (*mongo.UpdateResult, error) {
	for attempt := 0; attempt < maxRuleWriteAttempts; attempt++ {
		res := &mongo.UpdateResult{}
		found, err := w.writeOne(ctx, coll, filter, func(ctx context.Context, f bson.D) (int64, error) {
			r, err := coll.UpdateOne(ctx, f, update)
			if err != nil {
				return 0, err
			}
			res = r
			return r.MatchedCount, nil
		})
		if err != nil || found || !upsert {
			return res, err
		}
		r, retry, err := w.upsertInsert(ctx, coll, filter, update)
		if !retry {
			return r, err
		}
	}
	return nil, errWriteChanged
}

// updateMany is UpdateMany with the rule checked against every document.
func (w *docWriteRule) updateMany(ctx context.Context, coll *mongo.Collection, filter bson.D, update interface{}, upsert bool) (*mongo.UpdateResult, error) {
	docs, err := w.collect(ctx, coll, filter)
	if err != nil {
		return nil, err
	}
	if len(docs) == 0 && upsert {
		r, retry, err := w.upsertInsert(ctx, coll, filter, update)
		if !retry {
			return r, err
		}
		// A matching document appeared: check it like any other.
		if docs, err = w.collect(ctx, coll, filter); err != nil {
			return nil, err
		}
	}
	var modified int64
	matched, err := w.writeEach(ctx, coll, filter, docs, func(ctx context.Context, f bson.D) (int64, error) {
		r, err := coll.UpdateOne(ctx, f, update)
		if err != nil {
			return 0, err
		}
		modified += r.ModifiedCount
		return r.MatchedCount, nil
	})
	return &mongo.UpdateResult{MatchedCount: matched, ModifiedCount: modified}, err
}

// deleteOne is DeleteOne with the rule checked against the document.
func (w *docWriteRule) deleteOne(ctx context.Context, coll *mongo.Collection, filter bson.D) (int64, error) {
	var deleted int64
	_, err := w.writeOne(ctx, coll, filter, func(ctx context.Context, f bson.D) (int64, error) {
		r, err := coll.DeleteOne(ctx, f)
		if err != nil {
			return 0, err
		}
		deleted = r.DeletedCount
		return deleted, nil
	})
	return deleted, err
}

// deleteMany is DeleteMany with the rule checked against every document.
func (w *docWriteRule) deleteMany(ctx context.Context, coll *mongo.Collection, filter bson.D) (int64, error) {
	docs, err := w.collect(ctx, coll, filter)
	if err != nil {
		return 0, err
	}
	return w.writeEach(ctx, coll, filter, docs, func(ctx context.Context, f bson.D) (int64, error) {
		r, err := coll.DeleteOne(ctx, f)
		if err != nil {
			return 0, err
		}
		return r.DeletedCount, nil
	})
}

// writeError keeps a status error from a checked write and wraps any other
// as Internal.
func writeError(msg string, err error) error {
	if _, ok := status.FromError(err); ok {
		return err
	}
	return status.Errorf(codes.Internal, "%s: %v", msg, err)
}
