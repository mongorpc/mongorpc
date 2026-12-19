//go:build integration

package mongorpc_test

import (
	"context"
	"sync"
	"testing"

	"go.mongodb.org/mongo-driver/v2/bson"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	mongorpcv1 "github.com/mongorpc/mongorpc/gen/mongorpc/v1"
)

func idemCounter(t *testing.T, coll string) *mongorpcv1.ObjectId {
	t.Helper()
	ctx := context.Background()
	_ = testDB.Client().Database("mongorpc_test").Collection(coll).Drop(ctx)
	resp, err := testServer.CreateDocument(ctx, &mongorpcv1.CreateDocumentRequest{
		Database: "mongorpc_test", Collection: coll,
		Document: &mongorpcv1.Document{Fields: map[string]*mongorpcv1.Value{
			"n": {ValueType: &mongorpcv1.Value_Int32Value{Int32Value: 0}},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return resp.Document.Id
}

func incRequest(coll string, id *mongorpcv1.ObjectId, key string) *mongorpcv1.UpdateDocumentRequest {
	return &mongorpcv1.UpdateDocumentRequest{
		Database: "mongorpc_test", Collection: coll, Id: id, IdempotencyKey: key,
		Update: &mongorpcv1.UpdateSpec{UpdateType: &mongorpcv1.UpdateSpec_Operators{
			Operators: &mongorpcv1.UpdateOperators{Inc: map[string]*mongorpcv1.Value{
				"n": {ValueType: &mongorpcv1.Value_Int32Value{Int32Value: 1}},
			}},
		}},
	}
}

func counterValue(t *testing.T, coll string, id *mongorpcv1.ObjectId) int32 {
	t.Helper()
	oid, _ := bson.ObjectIDFromHex(id.Hex)
	var doc struct {
		N int32 `bson:"n"`
	}
	if err := testDB.Client().Database("mongorpc_test").Collection(coll).FindOne(context.Background(), bson.D{{Key: "_id", Value: oid}}).Decode(&doc); err != nil {
		t.Fatal(err)
	}
	return doc.N
}

func TestIdempotentIncAppliesOnce_Integration(t *testing.T) {
	id := idemCounter(t, "idem_inc")
	key := bson.NewObjectID().Hex()
	for i := 0; i < 3; i++ {
		resp, err := testServer.UpdateDocument(asUser("alice"), incRequest("idem_inc", id, key))
		if err != nil {
			t.Fatal(err)
		}
		if resp.WriteResult.ModifiedCount != 1 {
			t.Fatalf("attempt %d: modified %d, want the first result (1)", i, resp.WriteResult.ModifiedCount)
		}
	}
	if n := counterValue(t, "idem_inc", id); n != 1 {
		t.Fatalf("n = %d, want 1", n)
	}
	// Without a key every call applies.
	if _, err := testServer.UpdateDocument(asUser("alice"), incRequest("idem_inc", id, "")); err != nil {
		t.Fatal(err)
	}
	if n := counterValue(t, "idem_inc", id); n != 2 {
		t.Fatalf("n = %d, want 2", n)
	}
}

func TestIdempotentConcurrentRetries_Integration(t *testing.T) {
	id := idemCounter(t, "idem_race")
	key := bson.NewObjectID().Hex()
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := testServer.UpdateDocument(asUser("alice"), incRequest("idem_race", id, key))
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		// A loser may see a write conflict; a retry of it then replays.
		if err != nil && status.Code(err) != codes.Internal {
			t.Fatal(err)
		}
	}
	if _, err := testServer.UpdateDocument(asUser("alice"), incRequest("idem_race", id, key)); err != nil {
		t.Fatal(err)
	}
	if n := counterValue(t, "idem_race", id); n != 1 {
		t.Fatalf("n = %d, want 1", n)
	}
}

func TestIdempotentKeyScopeAndMisuse_Integration(t *testing.T) {
	id := idemCounter(t, "idem_scope")
	key := bson.NewObjectID().Hex()
	if _, err := testServer.UpdateDocument(asUser("alice"), incRequest("idem_scope", id, key)); err != nil {
		t.Fatal(err)
	}
	// Another user with the same key is a different write.
	if _, err := testServer.UpdateDocument(asUser("bob"), incRequest("idem_scope", id, key)); err != nil {
		t.Fatal(err)
	}
	if n := counterValue(t, "idem_scope", id); n != 2 {
		t.Fatalf("n = %d, want 2", n)
	}
	// The same key for a different request is refused.
	other := incRequest("idem_scope", id, key)
	other.Update.GetOperators().Inc["n"] = &mongorpcv1.Value{ValueType: &mongorpcv1.Value_Int32Value{Int32Value: 5}}
	if _, err := testServer.UpdateDocument(asUser("alice"), other); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("got %v, want FailedPrecondition", err)
	}
	inTxn := incRequest("idem_scope", id, "k2")
	inTxn.Transaction = []byte("txn")
	if _, err := testServer.UpdateDocument(asUser("alice"), inTxn); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("got %v, want InvalidArgument", err)
	}
}

func TestIdempotentCreateReturnsSameDocument_Integration(t *testing.T) {
	ctx := asUser("alice")
	_ = testDB.Client().Database("mongorpc_test").Collection("idem_create").Drop(context.Background())
	req := &mongorpcv1.CreateDocumentRequest{
		Database: "mongorpc_test", Collection: "idem_create", IdempotencyKey: bson.NewObjectID().Hex(),
		Document: &mongorpcv1.Document{Fields: map[string]*mongorpcv1.Value{
			"title": {ValueType: &mongorpcv1.Value_StringValue{StringValue: "hello"}},
		}},
	}
	first, err := testServer.CreateDocument(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	// A retry sends the original request again, without the server-set _id.
	retry := &mongorpcv1.CreateDocumentRequest{
		Database: req.Database, Collection: req.Collection, IdempotencyKey: req.IdempotencyKey,
		Document: &mongorpcv1.Document{Fields: map[string]*mongorpcv1.Value{
			"title": {ValueType: &mongorpcv1.Value_StringValue{StringValue: "hello"}},
		}},
	}
	second, err := testServer.CreateDocument(ctx, retry)
	if err != nil {
		t.Fatal(err)
	}
	if first.Document.Id.Hex != second.Document.Id.Hex || second.Document.Fields["title"].GetStringValue() != "hello" {
		t.Fatalf("replay returned %v, first was %v", second.Document, first.Document)
	}
	n, err := testDB.Client().Database("mongorpc_test").Collection("idem_create").CountDocuments(context.Background(), bson.D{})
	if err != nil || n != 1 {
		t.Fatalf("count = %d (%v), want 1", n, err)
	}
}
