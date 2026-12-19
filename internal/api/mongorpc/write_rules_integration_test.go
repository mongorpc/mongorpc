//go:build integration

package mongorpc_test

import (
	"context"
	"testing"

	"go.mongodb.org/mongo-driver/v2/bson"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	mongorpcv1 "github.com/mongorpc/mongorpc/gen/mongorpc/v1"
	mongorpcapi "github.com/mongorpc/mongorpc/internal/api/mongorpc"
	"github.com/mongorpc/mongorpc/internal/rules"
)

// todoServer seeds alice's and bob's todos and returns a server whose
// update and delete rules only let owners change their own todos.
func todoServer(t *testing.T, coll string, update, del string) (*mongorpcapi.Server, *rules.Engine, bson.ObjectID, bson.ObjectID) {
	t.Helper()
	engine, err := rules.NewEngine()
	if err != nil {
		t.Fatal(err)
	}
	path := "mongorpc_test/" + coll
	for op, allow := range map[string]string{"read": "auth.userId != ''", "update": update, "delete": del} {
		if err := engine.AddRule(path, op, allow); err != nil {
			t.Fatal(err)
		}
	}
	c := testDB.Client().Database("mongorpc_test").Collection(coll)
	_ = c.Drop(context.Background())
	aliceID, bobID := bson.NewObjectID(), bson.NewObjectID()
	if _, err := c.InsertMany(context.Background(), []interface{}{
		// A string that starts with $ and a nested document check that the
		// unchanged-document filter matches stored values literally.
		bson.D{{Key: "_id", Value: aliceID}, {Key: "owner", Value: "alice"}, {Key: "title", Value: "$milk"}, {Key: "meta", Value: bson.D{{Key: "tags", Value: bson.A{"a", 1}}}}},
		bson.D{{Key: "_id", Value: bobID}, {Key: "owner", Value: "bob"}, {Key: "title", Value: "eggs"}},
	}); err != nil {
		t.Fatal(err)
	}
	return mongorpcapi.NewServer(testDB, engine, "", ""), engine, aliceID, bobID
}

// viaRules calls a unary handler through the rules interceptor, as the
// server's interceptor chain does.
func viaRules[Req, Resp any](ctx context.Context, engine *rules.Engine, method string, req Req, h func(context.Context, Req) (Resp, error)) (Resp, error) {
	var zero Resp
	out, err := rules.RulesInterceptor(engine)(ctx, req, &grpc.UnaryServerInfo{FullMethod: "/mongorpc.v1.MongoRPC/" + method},
		func(ctx context.Context, r interface{}) (interface{}, error) { return h(ctx, r.(Req)) })
	if err != nil {
		return zero, err
	}
	return out.(Resp), nil
}

func countTodos(t *testing.T, coll string, filter bson.D) int64 {
	t.Helper()
	n, err := testDB.Client().Database("mongorpc_test").Collection(coll).CountDocuments(context.Background(), filter)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func wantDenied(t *testing.T, what string, err error) {
	t.Helper()
	if status.Code(err) != codes.PermissionDenied {
		t.Fatalf("%s: got %v, want PermissionDenied", what, err)
	}
}

const ownerOnly = "existing.owner == auth.userId"

func setTitle(title string) *mongorpcv1.UpdateSpec {
	return &mongorpcv1.UpdateSpec{UpdateType: &mongorpcv1.UpdateSpec_Operators{Operators: &mongorpcv1.UpdateOperators{Set: map[string]*mongorpcv1.Value{
		"title": {ValueType: &mongorpcv1.Value_StringValue{StringValue: title}},
	}}}}
}

func ownerFilter(owner string) *mongorpcv1.Filter {
	return &mongorpcv1.Filter{FilterType: &mongorpcv1.Filter_Raw{Raw: &mongorpcv1.MapValue{Fields: map[string]*mongorpcv1.Value{
		"owner": {ValueType: &mongorpcv1.Value_StringValue{StringValue: owner}},
	}}}}
}

func TestOwnerRuleDeleteDocument_Integration(t *testing.T) {
	const coll = "owner_delete"
	srv, engine, aliceID, bobID := todoServer(t, coll, ownerOnly, ownerOnly)

	// Bob cannot delete alice's todo by id.
	_, err := viaRules(asUser("bob"), engine, "DeleteDocument",
		&mongorpcv1.DeleteDocumentRequest{Database: "mongorpc_test", Collection: coll, Id: &mongorpcv1.ObjectId{Hex: aliceID.Hex()}}, srv.DeleteDocument)
	wantDenied(t, "bob deleting alice's todo", err)
	if countTodos(t, coll, bson.D{{Key: "_id", Value: aliceID}}) != 1 {
		t.Fatal("alice's todo was deleted")
	}

	// Each owner can delete their own.
	for user, id := range map[string]bson.ObjectID{"alice": aliceID, "bob": bobID} {
		resp, err := viaRules(asUser(user), engine, "DeleteDocument",
			&mongorpcv1.DeleteDocumentRequest{Database: "mongorpc_test", Collection: coll, Id: &mongorpcv1.ObjectId{Hex: id.Hex()}}, srv.DeleteDocument)
		if err != nil || resp.GetWriteResult().GetDeletedCount() != 1 {
			t.Fatalf("%s deleting own todo: %v, %v", user, resp, err)
		}
	}

	// A missing document deletes nothing.
	resp, err := viaRules(asUser("bob"), engine, "DeleteDocument",
		&mongorpcv1.DeleteDocumentRequest{Database: "mongorpc_test", Collection: coll, Id: &mongorpcv1.ObjectId{Hex: bobID.Hex()}}, srv.DeleteDocument)
	if err != nil || resp.GetWriteResult().GetDeletedCount() != 0 {
		t.Fatalf("deleting a missing todo: %v, %v", resp, err)
	}
}

func TestOwnerRuleUpdateDocument_Integration(t *testing.T) {
	const coll = "owner_update"
	srv, engine, aliceID, _ := todoServer(t, coll, ownerOnly, ownerOnly)
	update := func(user string, id bson.ObjectID, key string) (*mongorpcv1.UpdateDocumentResponse, error) {
		return viaRules(asUser(user), engine, "UpdateDocument", &mongorpcv1.UpdateDocumentRequest{
			Database: "mongorpc_test", Collection: coll, Id: &mongorpcv1.ObjectId{Hex: id.Hex()},
			Update: setTitle(user + " was here"), ReturnDocument: true, IdempotencyKey: key,
		}, srv.UpdateDocument)
	}

	_, err := update("bob", aliceID, "")
	wantDenied(t, "bob updating alice's todo", err)
	if countTodos(t, coll, bson.D{{Key: "title", Value: "$milk"}}) != 1 {
		t.Fatal("alice's todo changed")
	}

	resp, err := update("alice", aliceID, "")
	if err != nil || resp.GetWriteResult().GetModifiedCount() != 1 {
		t.Fatalf("alice updating her todo: %v, %v", resp, err)
	}
	if resp.GetDocument().GetFields()["title"].GetStringValue() != "alice was here" {
		t.Fatalf("returned document: %v", resp.GetDocument())
	}

	// The same check holds inside an idempotent write's transaction.
	_, err = update("bob", aliceID, "bob-"+aliceID.Hex())
	wantDenied(t, "bob's idempotent update", err)
	if _, err := update("alice", aliceID, "alice-"+aliceID.Hex()); err != nil {
		t.Fatalf("alice's idempotent update: %v", err)
	}
}

func TestOwnerRuleUpsert_Integration(t *testing.T) {
	const coll = "owner_upsert"
	upsert := func(srv *mongorpcapi.Server, engine *rules.Engine, user string, id bson.ObjectID) (*mongorpcv1.UpdateDocumentResponse, error) {
		return viaRules(asUser(user), engine, "UpdateDocument", &mongorpcv1.UpdateDocumentRequest{
			Database: "mongorpc_test", Collection: coll, Id: &mongorpcv1.ObjectId{Hex: id.Hex()},
			Update: setTitle("new"), Upsert: true,
		}, srv.UpdateDocument)
	}

	// A rule that needs an owner denies upserts that would insert.
	srv, engine, _, _ := todoServer(t, coll, ownerOnly, ownerOnly)
	_, err := upsert(srv, engine, "bob", bson.NewObjectID())
	wantDenied(t, "insert-upsert under an owner-only rule", err)

	// A rule that allows an empty `existing` lets them insert, but still
	// guards stored documents.
	srv, engine, aliceID, _ := todoServer(t, coll, "existing.size() == 0 || existing.owner == auth.userId", ownerOnly)
	newID := bson.NewObjectID()
	resp, err := upsert(srv, engine, "bob", newID)
	if err != nil || resp.GetWriteResult().GetUpsertedId().GetHex() != newID.Hex() {
		t.Fatalf("bob's insert-upsert: %v, %v", resp, err)
	}
	_, err = upsert(srv, engine, "bob", aliceID)
	wantDenied(t, "bob upserting alice's todo", err)
}

func TestOwnerRuleManyWrites_Integration(t *testing.T) {
	const coll = "owner_many"
	srv, engine, _, _ := todoServer(t, coll, ownerOnly, ownerOnly)

	// A filter that reaches alice's todo is denied as a whole.
	_, err := viaRules(asUser("bob"), engine, "UpdateMany",
		&mongorpcv1.UpdateManyRequest{Database: "mongorpc_test", Collection: coll, Update: setTitle("bob")}, srv.UpdateMany)
	wantDenied(t, "bob updating every todo", err)
	_, err = viaRules(asUser("bob"), engine, "DeleteMany",
		&mongorpcv1.DeleteManyRequest{Database: "mongorpc_test", Collection: coll}, srv.DeleteMany)
	wantDenied(t, "bob deleting every todo", err)
	if countTodos(t, coll, bson.D{}) != 2 || countTodos(t, coll, bson.D{{Key: "title", Value: "bob"}}) != 0 {
		t.Fatal("a denied write changed documents")
	}

	// Filtering on his own todos works.
	up, err := viaRules(asUser("bob"), engine, "UpdateMany",
		&mongorpcv1.UpdateManyRequest{Database: "mongorpc_test", Collection: coll, Filter: ownerFilter("bob"), Update: setTitle("bob")}, srv.UpdateMany)
	if err != nil || up.GetWriteResult().GetMatchedCount() != 1 || up.GetWriteResult().GetModifiedCount() != 1 {
		t.Fatalf("bob updating his todos: %v, %v", up, err)
	}
	del, err := viaRules(asUser("bob"), engine, "DeleteMany",
		&mongorpcv1.DeleteManyRequest{Database: "mongorpc_test", Collection: coll, Filter: ownerFilter("bob")}, srv.DeleteMany)
	if err != nil || del.GetWriteResult().GetDeletedCount() != 1 {
		t.Fatalf("bob deleting his todos: %v, %v", del, err)
	}
	if countTodos(t, coll, bson.D{{Key: "owner", Value: "alice"}}) != 1 {
		t.Fatal("alice's todo is gone")
	}
}

// A delete rule that does not read `existing` is still decided once per
// request, so it cannot tell owners apart: write owner-only rules with
// `existing`.
func TestSignedInDeleteRuleIsNotOwnerOnly_Integration(t *testing.T) {
	const coll = "signed_in_delete"
	srv, engine, aliceID, _ := todoServer(t, coll, "auth.userId != ''", "auth.userId != ''")
	if _, err := viaRules(context.Background(), engine, "DeleteDocument",
		&mongorpcv1.DeleteDocumentRequest{Database: "mongorpc_test", Collection: coll, Id: &mongorpcv1.ObjectId{Hex: aliceID.Hex()}}, srv.DeleteDocument); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("anonymous delete: got %v, want PermissionDenied", err)
	}
	resp, err := viaRules(asUser("bob"), engine, "DeleteDocument",
		&mongorpcv1.DeleteDocumentRequest{Database: "mongorpc_test", Collection: coll, Id: &mongorpcv1.ObjectId{Hex: aliceID.Hex()}}, srv.DeleteDocument)
	if err != nil || resp.GetWriteResult().GetDeletedCount() != 1 {
		t.Fatalf("signed-in delete: %v, %v", resp, err)
	}
}

// A field filter used to be ignored, so DeleteMany matched every document.
func TestUnsupportedFilterIsRejected_Integration(t *testing.T) {
	const coll = "field_filter"
	srv, _, _, _ := todoServer(t, coll, ownerOnly, ownerOnly)
	_, err := srv.DeleteMany(context.Background(), &mongorpcv1.DeleteManyRequest{
		Database: "mongorpc_test", Collection: coll,
		Filter: &mongorpcv1.Filter{FilterType: &mongorpcv1.Filter_Field{Field: &mongorpcv1.FieldFilter{
			Field: "owner", Op: mongorpcv1.FieldFilter_EQUAL,
			Value: &mongorpcv1.Value{ValueType: &mongorpcv1.Value_StringValue{StringValue: "bob"}},
		}}},
	})
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("got %v, want InvalidArgument", err)
	}
	if countTodos(t, coll, bson.D{}) != 2 {
		t.Fatal("documents were deleted")
	}
}
