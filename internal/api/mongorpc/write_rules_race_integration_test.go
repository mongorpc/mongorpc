//go:build integration

package mongorpc

import (
	"context"
	"os"
	"testing"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/mongorpc/mongorpc/internal/auth"
	"github.com/mongorpc/mongorpc/internal/rules"
)

func raceCollection(t *testing.T, name string) *mongo.Collection {
	t.Helper()
	uri := os.Getenv("MONGODB_URI")
	if uri == "" {
		uri = "mongodb://root:password@localhost:27018/?authSource=admin"
	}
	client, err := mongo.Connect(options.Client().ApplyURI(uri))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Disconnect(context.Background()) })
	coll := client.Database("mongorpc_test").Collection(name)
	_ = coll.Drop(context.Background())
	return coll
}

// A document that changes between the rule check and the write is checked
// again as it is now: here it is handed to alice in between, so bob's
// delete must be denied rather than applied to the document he checked.
func TestWriteRuleRechecksConcurrentChange_Integration(t *testing.T) {
	coll := raceCollection(t, "write_rule_race")
	ctx := context.Background()
	id := bson.NewObjectID()
	if _, err := coll.InsertOne(ctx, bson.D{{Key: "_id", Value: id}, {Key: "owner", Value: "bob"}}); err != nil {
		t.Fatal(err)
	}

	engine, err := rules.NewEngine()
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.AddRule("mongorpc_test/write_rule_race", "delete", "existing.owner == auth.userId"); err != nil {
		t.Fatal(err)
	}
	s := &Server{rules: engine}
	bob := auth.WithPrincipal(ctx, &auth.Principal{Method: auth.MethodJWT, UserID: "bob"})
	w := s.writeRule(bob, rules.OpDelete, "mongorpc_test", "write_rule_race", nil)
	if w == nil {
		t.Fatal("expected a per-document rule")
	}

	calls := 0
	_, err = w.writeOne(bob, coll, bson.D{{Key: "_id", Value: id}}, func(ctx context.Context, f bson.D) (int64, error) {
		calls++
		if calls == 1 {
			// Someone else changes the owner after bob's check passed.
			if _, err := coll.UpdateOne(ctx, bson.D{{Key: "_id", Value: id}}, bson.D{{Key: "$set", Value: bson.D{{Key: "owner", Value: "alice"}}}}); err != nil {
				t.Fatal(err)
			}
		}
		r, err := coll.DeleteOne(ctx, f)
		if err != nil {
			return 0, err
		}
		return r.DeletedCount, nil
	})
	if status.Code(err) != codes.PermissionDenied {
		t.Fatalf("got %v, want PermissionDenied", err)
	}
	if calls != 1 {
		t.Fatalf("write attempted %d times, want 1", calls)
	}
	if n, _ := coll.CountDocuments(ctx, bson.D{{Key: "_id", Value: id}}); n != 1 {
		t.Fatal("the document was deleted")
	}
}
