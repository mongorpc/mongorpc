package mongorpc

import (
	"errors"
	"testing"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	mongorpcv1 "github.com/mongorpc/mongorpc/gen/mongorpc/v1"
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
