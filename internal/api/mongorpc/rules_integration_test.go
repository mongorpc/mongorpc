//go:build integration

package mongorpc_test

import (
	"context"
	"testing"

	"go.mongodb.org/mongo-driver/v2/bson"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	mongorpcv1 "github.com/mongorpc/mongorpc/gen/mongorpc/v1"
	mongorpcapi "github.com/mongorpc/mongorpc/internal/api/mongorpc"
	"github.com/mongorpc/mongorpc/internal/auth"
	"github.com/mongorpc/mongorpc/internal/rules"
)

// ownerServer seeds a collection with alice's and bob's notes and returns a
// server whose read rule only lets owners read their notes.
func ownerServer(t *testing.T, coll string) (*mongorpcapi.Server, bson.ObjectID, bson.ObjectID) {
	t.Helper()
	engine, err := rules.NewEngine()
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.AddRule("mongorpc_test/"+coll, "read", "existing.owner == auth.userId"); err != nil {
		t.Fatal(err)
	}
	c := testDB.Client().Database("mongorpc_test").Collection(coll)
	_ = c.Drop(context.Background())
	aliceID, bobID := bson.NewObjectID(), bson.NewObjectID()
	if _, err := c.InsertMany(context.Background(), []interface{}{
		bson.M{"_id": aliceID, "owner": "alice", "meta": bson.M{"tag": "a"}},
		bson.M{"_id": bobID, "owner": "bob", "meta": bson.M{"tag": "b"}},
	}); err != nil {
		t.Fatal(err)
	}
	return mongorpcapi.NewServer(testDB, engine, "", ""), aliceID, bobID
}

func asUser(id string) context.Context {
	return auth.WithPrincipal(context.Background(), &auth.Principal{Method: auth.MethodJWT, UserID: id})
}

func TestReadRulesFilterListDocuments_Integration(t *testing.T) {
	srv, _, _ := ownerServer(t, "rules_list")
	resp, err := srv.ListDocuments(asUser("alice"), &mongorpcv1.ListDocumentsRequest{Database: "mongorpc_test", Collection: "rules_list"})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.Documents) != 1 || resp.Documents[0].Fields["owner"].GetStringValue() != "alice" {
		t.Fatalf("alice got %v", resp.Documents)
	}
	// Nested documents come back as maps, not strings.
	if resp.Documents[0].Fields["meta"].GetMapValue().GetFields()["tag"].GetStringValue() != "a" {
		t.Fatalf("nested document not converted: %v", resp.Documents[0].Fields["meta"])
	}
	resp, err = srv.ListDocuments(asUser("mallory"), &mongorpcv1.ListDocumentsRequest{Database: "mongorpc_test", Collection: "rules_list"})
	if err != nil || len(resp.Documents) != 0 {
		t.Fatalf("mallory got %d docs, err %v", len(resp.Documents), err)
	}
}

func TestReadRulesGetDocument_Integration(t *testing.T) {
	srv, aliceID, bobID := ownerServer(t, "rules_get")
	if _, err := srv.GetDocument(asUser("alice"), &mongorpcv1.GetDocumentRequest{Database: "mongorpc_test", Collection: "rules_get", Id: &mongorpcv1.ObjectId{Hex: aliceID.Hex()}}); err != nil {
		t.Fatalf("alice reading her note: %v", err)
	}
	_, err := srv.GetDocument(asUser("alice"), &mongorpcv1.GetDocumentRequest{Database: "mongorpc_test", Collection: "rules_get", Id: &mongorpcv1.ObjectId{Hex: bobID.Hex()}})
	if status.Code(err) != codes.PermissionDenied {
		t.Fatalf("alice reading bob's note: got %v, want PermissionDenied", err)
	}
}

type queryStream struct {
	watchStream
	docs []*mongorpcv1.Document
}

func (q *queryStream) Send(r *mongorpcv1.RunQueryResponse) error {
	q.docs = append(q.docs, r.Document)
	return nil
}

type batchStream struct {
	watchStream
	found, missing int
}

func (b *batchStream) Send(r *mongorpcv1.BatchGetDocumentsResponse) error {
	if r.GetFound() != nil {
		b.found++
	} else {
		b.missing++
	}
	return nil
}

func TestReadRulesFilterStreams_Integration(t *testing.T) {
	srv, aliceID, bobID := ownerServer(t, "rules_stream")

	qs := &queryStream{watchStream: watchStream{ctx: asUser("bob")}}
	if err := srv.RunQuery(&mongorpcv1.RunQueryRequest{Query: &mongorpcv1.Query{Database: "mongorpc_test", Collection: "rules_stream"}}, qs); err != nil {
		t.Fatal(err)
	}
	if len(qs.docs) != 1 || qs.docs[0].Fields["owner"].GetStringValue() != "bob" {
		t.Fatalf("bob's query returned %v", qs.docs)
	}

	bs := &batchStream{watchStream: watchStream{ctx: asUser("bob")}}
	if err := srv.BatchGetDocuments(&mongorpcv1.BatchGetDocumentsRequest{
		Database: "mongorpc_test", Collection: "rules_stream",
		Ids: []*mongorpcv1.ObjectId{{Hex: aliceID.Hex()}, {Hex: bobID.Hex()}},
	}, bs); err != nil {
		t.Fatal(err)
	}
	if bs.found != 1 || bs.missing != 1 {
		t.Fatalf("bob's batch get: found %d, missing %d", bs.found, bs.missing)
	}
}

func TestCreateDocumentDuplicateIsAlreadyExists_Integration(t *testing.T) {
	id := bson.NewObjectID()
	req := &mongorpcv1.CreateDocumentRequest{
		Database: "mongorpc_test", Collection: "dup",
		Document: &mongorpcv1.Document{Fields: map[string]*mongorpcv1.Value{
			"_id": {ValueType: &mongorpcv1.Value_ObjectIdValue{ObjectIdValue: &mongorpcv1.ObjectId{Hex: id.Hex()}}},
		}},
	}
	if _, err := testServer.CreateDocument(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if _, err := testServer.CreateDocument(context.Background(), req); status.Code(err) != codes.AlreadyExists {
		t.Fatalf("got %v, want AlreadyExists", err)
	}
}
