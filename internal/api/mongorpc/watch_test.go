package mongorpc

import (
	"context"
	"errors"
	"math"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	mongorpcv1 "github.com/mongorpc/mongorpc/gen/mongorpc/v1"
	"github.com/mongorpc/mongorpc/internal/auth"
	"github.com/mongorpc/mongorpc/internal/rules"
)

func TestChangeStreamError(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want codes.Code
	}{
		{"history lost", mongo.CommandError{Code: 286, Name: "ChangeStreamHistoryLost"}, codes.OutOfRange},
		{"fatal", mongo.CommandError{Code: 280, Name: "ChangeStreamFatalError"}, codes.OutOfRange},
		{"invalid token", mongo.CommandError{Code: 260, Name: "InvalidResumeToken"}, codes.OutOfRange},
		{"other server error", mongo.CommandError{Code: 13, Name: "Unauthorized"}, codes.Internal},
		{"plain error", errors.New("boom"), codes.Internal},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := status.Code(changeStreamError("x", tc.err)); got != tc.want {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}

func TestWatchPipeline(t *testing.T) {
	match := &mongorpcv1.PipelineStage{StageType: &mongorpcv1.PipelineStage_Match{Match: &mongorpcv1.MatchStage{}}}
	raw := &mongorpcv1.PipelineStage{StageType: &mongorpcv1.PipelineStage_Raw{Raw: &mongorpcv1.MapValue{}}}

	if _, err := watchPipeline([]*mongorpcv1.PipelineStage{match}, false); err != nil {
		t.Fatalf("$match should be allowed: %v", err)
	}
	if _, err := watchPipeline([]*mongorpcv1.PipelineStage{match, raw}, false); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("raw stage for ruled caller: got %v, want InvalidArgument", err)
	}
	rawMatch := &mongorpcv1.PipelineStage{StageType: &mongorpcv1.PipelineStage_Raw{Raw: &mongorpcv1.MapValue{Fields: map[string]*mongorpcv1.Value{
		"$match": {ValueType: &mongorpcv1.Value_MapValue{MapValue: &mongorpcv1.MapValue{}}},
	}}}}
	if _, err := watchPipeline([]*mongorpcv1.PipelineStage{rawMatch}, false); err != nil {
		t.Fatalf("raw $match should be allowed: %v", err)
	}
	rawMatchPlus := &mongorpcv1.PipelineStage{StageType: &mongorpcv1.PipelineStage_Raw{Raw: &mongorpcv1.MapValue{Fields: map[string]*mongorpcv1.Value{
		"$match":     {ValueType: &mongorpcv1.Value_MapValue{MapValue: &mongorpcv1.MapValue{}}},
		"$addFields": {ValueType: &mongorpcv1.Value_MapValue{MapValue: &mongorpcv1.MapValue{}}},
	}}}}
	if _, err := watchPipeline([]*mongorpcv1.PipelineStage{rawMatchPlus}, false); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("raw stage with extra keys: got %v", err)
	}
}

func TestChangeStreamOptions(t *testing.T) {
	tok, _ := bson.Marshal(bson.M{"_data": "00"})
	if _, err := changeStreamOptions(&mongorpcv1.ChangeStreamOptions{ResumeAfter: tok}); err != nil {
		t.Fatalf("valid token rejected: %v", err)
	}
	if _, err := changeStreamOptions(&mongorpcv1.ChangeStreamOptions{ResumeAfter: []byte{1, 2, 3}}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("malformed token: got %v", err)
	}
	if _, err := changeStreamOptions(&mongorpcv1.ChangeStreamOptions{ResumeAfter: tok, StartAfter: tok}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("two start points: got %v", err)
	}
}

func TestDecodeChangeNestedDocsAreMaps(t *testing.T) {
	raw, _ := bson.Marshal(bson.D{
		{Key: "operationType", Value: "insert"},
		{Key: "fullDocument", Value: bson.D{{Key: "owner", Value: "alice"}, {Key: "meta", Value: bson.D{{Key: "a", Value: 1}}}}},
		{Key: "documentKey", Value: bson.D{{Key: "_id", Value: bson.NewObjectID()}}},
	})
	change, err := decodeChange(raw)
	if err != nil {
		t.Fatal(err)
	}
	full, ok := change["fullDocument"].(bson.M)
	if !ok {
		t.Fatalf("fullDocument is %T, want bson.M", change["fullDocument"])
	}
	if _, ok := full["meta"].(bson.M); !ok {
		t.Fatalf("nested doc is %T, want bson.M", full["meta"])
	}
	ev := changeToEvent("db", "c", change)
	if ev.FullDocument == nil || ev.DocumentKey == nil {
		t.Fatalf("event missing fullDocument or documentKey: %+v", ev)
	}
}

func TestChangeStreamOptionsOperationTimeRange(t *testing.T) {
	for _, ts := range []*timestamppb.Timestamp{
		{Seconds: -1},
		{Seconds: 1 << 32},
		{Seconds: 1, Nanos: -1},
	} {
		if _, err := changeStreamOptions(&mongorpcv1.ChangeStreamOptions{StartAtOperationTime: ts}); status.Code(err) != codes.InvalidArgument {
			t.Fatalf("%v: got %v, want InvalidArgument", ts, err)
		}
	}
	if _, err := changeStreamOptions(&mongorpcv1.ChangeStreamOptions{StartAtOperationTime: &timestamppb.Timestamp{Seconds: 1700000000, Nanos: 3}}); err != nil {
		t.Fatalf("valid time rejected: %v", err)
	}
}

func TestTTLSeconds(t *testing.T) {
	for _, c := range []struct {
		in   time.Duration
		want int32
	}{
		{0, 1},
		{500 * time.Millisecond, 1},
		{24 * time.Hour, 86400},
		{time.Duration(math.MaxInt64), math.MaxInt32},
	} {
		if got := ttlSeconds(c.in); got != c.want {
			t.Errorf("ttlSeconds(%v) = %d, want %d", c.in, got, c.want)
		}
	}
}

func TestChangeStreamOptionsPreImages(t *testing.T) {
	cases := map[mongorpcv1.FullDocumentBeforeChange]bool{
		mongorpcv1.FullDocumentBeforeChange_FULL_DOCUMENT_BEFORE_CHANGE_UNSPECIFIED: false,
		mongorpcv1.FullDocumentBeforeChange_OFF:                                     false,
		mongorpcv1.FullDocumentBeforeChange_WHEN_AVAILABLE_BEFORE:                   true,
		mongorpcv1.FullDocumentBeforeChange_REQUIRED_BEFORE:                         true,
	}
	for mode, want := range cases {
		o := &mongorpcv1.ChangeStreamOptions{FullDocumentBeforeChange: mode}
		if got := wantsPreImages(o); got != want {
			t.Errorf("%v: wantsPreImages = %v, want %v", mode, got, want)
		}
		if _, err := changeStreamOptions(o); err != nil {
			t.Errorf("%v: %v", mode, err)
		}
	}
	if wantsPreImages(nil) {
		t.Error("nil options should not ask for pre-images")
	}
}

func TestSeenIDsEvictsOldest(t *testing.T) {
	s := newSeenIDs(2)
	s.add("a")
	s.add("b")
	s.add("a") // already present: no reordering, no growth
	s.add("c")
	if s.has("a") || !s.has("b") || !s.has("c") {
		t.Fatalf("got a=%v b=%v c=%v, want only b and c", s.has("a"), s.has("b"), s.has("c"))
	}
}

func TestDocumentKeyString(t *testing.T) {
	oid := bson.NewObjectID()
	cases := []struct {
		change bson.M
		want   string
	}{
		{bson.M{"documentKey": bson.M{"_id": oid}}, "oid:" + oid.Hex()},
		{bson.M{"documentKey": bson.M{"_id": "x"}}, "str:x"},
		{bson.M{}, ""},
	}
	for _, tc := range cases {
		if got := documentKeyString(tc.change); got != tc.want {
			t.Errorf("documentKeyString(%v) = %q, want %q", tc.change, got, tc.want)
		}
	}
	if documentKeyString(bson.M{"documentKey": bson.M{"_id": int32(7)}}) == "" {
		t.Error("numeric ids should get a key")
	}
}

// ownerRuleServer returns a server whose read rule lets owners read their
// documents, without a database: changeAllowed never touches one.
func ownerRuleServer(t *testing.T) *Server {
	t.Helper()
	engine, err := rules.NewEngine()
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.AddRule("app/todos", "read", "existing.owner == auth.userId"); err != nil {
		t.Fatal(err)
	}
	return NewServer(nil, engine, "", "")
}

func TestChangeAllowedDeletes(t *testing.T) {
	srv := ownerRuleServer(t)
	req := &mongorpcv1.WatchRequest{Database: "app", Collection: "todos"}
	alice := &auth.Principal{Method: auth.MethodJWT, UserID: "alice"}
	ctx := auth.WithPrincipal(context.Background(), alice)

	aliceDoc, bobDoc, unseen := bson.NewObjectID(), bson.NewObjectID(), bson.NewObjectID()
	del := func(id bson.ObjectID, pre bson.M) bson.M {
		c := bson.M{"operationType": "delete", "documentKey": bson.M{"_id": id}}
		if pre != nil {
			c["fullDocumentBeforeChange"] = pre
		}
		return c
	}

	t.Run("pre-image decides", func(t *testing.T) {
		seen := newSeenIDs(10)
		if !srv.changeAllowed(ctx, req, alice, del(aliceDoc, bson.M{"_id": aliceDoc, "owner": "alice"}), seen) {
			t.Error("alice should see the delete of her document")
		}
		if srv.changeAllowed(ctx, req, alice, del(bobDoc, bson.M{"_id": bobDoc, "owner": "bob"}), seen) {
			t.Error("alice should not see the delete of bob's document")
		}
	})

	t.Run("no pre-image, document seen on this stream", func(t *testing.T) {
		seen := newSeenIDs(10)
		insert := bson.M{"operationType": "insert", "documentKey": bson.M{"_id": aliceDoc}, "fullDocument": bson.M{"_id": aliceDoc, "owner": "alice"}}
		if !srv.changeAllowed(ctx, req, alice, insert, seen) {
			t.Fatal("alice should see her insert")
		}
		denied := bson.M{"operationType": "insert", "documentKey": bson.M{"_id": bobDoc}, "fullDocument": bson.M{"_id": bobDoc, "owner": "bob"}}
		if srv.changeAllowed(ctx, req, alice, denied, seen) {
			t.Fatal("alice should not see bob's insert")
		}
		if !srv.changeAllowed(ctx, req, alice, del(aliceDoc, nil), seen) {
			t.Error("a delete of a document sent on this stream should reach alice")
		}
		if srv.changeAllowed(ctx, req, alice, del(bobDoc, nil), seen) {
			t.Error("a delete of a document alice was never sent should be dropped")
		}
		if srv.changeAllowed(ctx, req, alice, del(unseen, nil), seen) {
			t.Error("a delete with neither pre-image nor history should be dropped under a field rule")
		}
	})
}

func TestChangeAllowedDeleteByIDOnlyRule(t *testing.T) {
	engine, err := rules.NewEngine()
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.AddRule("app/todos", "read", "auth.userId != ''"); err != nil {
		t.Fatal(err)
	}
	srv := NewServer(nil, engine, "", "")
	alice := &auth.Principal{Method: auth.MethodJWT, UserID: "alice"}
	ctx := auth.WithPrincipal(context.Background(), alice)
	change := bson.M{"operationType": "delete", "documentKey": bson.M{"_id": bson.NewObjectID()}}
	if !srv.changeAllowed(ctx, &mongorpcv1.WatchRequest{Database: "app", Collection: "todos"}, alice, change, newSeenIDs(10)) {
		t.Error("a rule that reads no document field should pass deletes without a pre-image")
	}
}

func TestPreImageReadableAndEvent(t *testing.T) {
	srv := ownerRuleServer(t)
	req := &mongorpcv1.WatchRequest{Database: "app", Collection: "todos"}
	alice := &auth.Principal{Method: auth.MethodJWT, UserID: "alice"}
	ctx := auth.WithPrincipal(context.Background(), alice)
	id := bson.NewObjectID()

	// Bob hands the document to alice: she may read the update, not bob's version.
	transfer := bson.M{
		"operationType":            "update",
		"documentKey":              bson.M{"_id": id},
		"fullDocument":             bson.M{"_id": id, "owner": "alice"},
		"fullDocumentBeforeChange": bson.M{"_id": id, "owner": "bob"},
	}
	if srv.preImageReadable(ctx, req, alice, transfer) {
		t.Error("alice should not read bob's pre-image")
	}
	if !srv.preImageReadable(ctx, req, alice, bson.M{"operationType": "insert"}) {
		t.Error("an event without a pre-image has nothing to hide")
	}

	event := changeToEvent("app", "todos", bson.M{
		"operationType":            "delete",
		"documentKey":              bson.M{"_id": id},
		"fullDocumentBeforeChange": bson.M{"_id": id, "owner": "alice"},
	})
	if event.GetFullDocumentBeforeChange().GetFields()["owner"].GetStringValue() != "alice" {
		t.Errorf("event pre-image not set: %v", event.GetFullDocumentBeforeChange())
	}
	if event.GetDocumentKey().GetHex() != id.Hex() {
		t.Errorf("document key = %v", event.GetDocumentKey())
	}
}
