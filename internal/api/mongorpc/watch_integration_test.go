//go:build integration

package mongorpc_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	mongorpcv1 "github.com/mongorpc/mongorpc/gen/mongorpc/v1"
	mongorpcapi "github.com/mongorpc/mongorpc/internal/api/mongorpc"
	"github.com/mongorpc/mongorpc/internal/auth"
	"github.com/mongorpc/mongorpc/internal/rules"
)

// watchStream collects the responses a Watch call sends.
type watchStream struct {
	grpc.ServerStream
	ctx  context.Context
	mu   sync.Mutex
	resp []*mongorpcv1.WatchResponse
	sent chan struct{}
}

func newWatchStream(ctx context.Context) *watchStream {
	return &watchStream{ctx: ctx, sent: make(chan struct{}, 1000)}
}

func (w *watchStream) Context() context.Context { return w.ctx }

func (w *watchStream) Send(r *mongorpcv1.WatchResponse) error {
	w.mu.Lock()
	w.resp = append(w.resp, r)
	w.mu.Unlock()
	w.sent <- struct{}{}
	return nil
}

func (w *watchStream) snapshot() []*mongorpcv1.WatchResponse {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]*mongorpcv1.WatchResponse(nil), w.resp...)
}

// waitFor waits until cond holds for the responses received so far.
func (w *watchStream) waitFor(t *testing.T, what string, cond func([]*mongorpcv1.WatchResponse) bool) []*mongorpcv1.WatchResponse {
	t.Helper()
	deadline := time.After(15 * time.Second)
	for {
		if r := w.snapshot(); cond(r) {
			return r
		}
		select {
		case <-w.sent:
		case <-deadline:
			t.Fatalf("timed out waiting for %s; got %d responses", what, len(w.snapshot()))
		}
	}
}

func events(rs []*mongorpcv1.WatchResponse) []*mongorpcv1.ChangeEvent {
	var out []*mongorpcv1.ChangeEvent
	for _, r := range rs {
		if r.Event != nil {
			out = append(out, r.Event)
		}
	}
	return out
}

func lastToken(rs []*mongorpcv1.WatchResponse) []byte {
	for i := len(rs) - 1; i >= 0; i-- {
		if len(rs[i].ResumeToken) > 0 {
			return rs[i].ResumeToken
		}
	}
	return nil
}

func startWatch(t *testing.T, srv *mongorpcapi.Server, ctx context.Context, req *mongorpcv1.WatchRequest) (*watchStream, chan error) {
	t.Helper()
	ws := newWatchStream(ctx)
	done := make(chan error, 1)
	go func() { done <- srv.Watch(req, ws) }()
	return ws, done
}

func insertRaw(t *testing.T, coll string, doc bson.M) {
	t.Helper()
	if _, err := testDB.Client().Database("mongorpc_test").Collection(coll).InsertOne(context.Background(), doc); err != nil {
		t.Fatalf("insert: %v", err)
	}
}

func TestWatch_SendsTokenOnOpenAndResumes_Integration(t *testing.T) {
	coll := "watch_resume"
	ctx, cancel := context.WithCancel(context.Background())
	ws, done := startWatch(t, testServer, ctx, &mongorpcv1.WatchRequest{Database: "mongorpc_test", Collection: coll})

	first := ws.waitFor(t, "initial token", func(r []*mongorpcv1.WatchResponse) bool { return len(r) > 0 })
	if first[0].Event != nil || len(first[0].ResumeToken) == 0 {
		t.Fatalf("first response should be an event-less token, got %+v", first[0])
	}

	insertRaw(t, coll, bson.M{"n": 1})
	got := ws.waitFor(t, "first event", func(r []*mongorpcv1.WatchResponse) bool { return len(events(r)) == 1 })
	token := lastToken(got)
	cancel()
	<-done

	// Changes made while disconnected arrive after resuming.
	insertRaw(t, coll, bson.M{"n": 2})
	insertRaw(t, coll, bson.M{"n": 3})

	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	ws2, _ := startWatch(t, testServer, ctx2, &mongorpcv1.WatchRequest{
		Database: "mongorpc_test", Collection: coll,
		Options: &mongorpcv1.ChangeStreamOptions{ResumeAfter: token},
	})
	resumed := ws2.waitFor(t, "missed events", func(r []*mongorpcv1.WatchResponse) bool { return len(events(r)) == 2 })
	for i, ev := range events(resumed) {
		if ev.OperationType != mongorpcv1.ChangeEventType_INSERT {
			t.Errorf("event %d: got %v, want INSERT", i, ev.OperationType)
		}
		if ev.ClusterTime == nil {
			t.Errorf("event %d: missing cluster_time", i)
		}
		if n := ev.FullDocument.GetFields()["n"]; n == nil {
			t.Errorf("event %d: missing fullDocument", i)
		}
	}
}

func TestWatch_HeartbeatAdvancesTokenPastFilteredEvents_Integration(t *testing.T) {
	coll := "watch_heartbeat"
	engine, err := rules.NewEngine()
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.AddRule("mongorpc_test/"+coll, "read", "existing.owner == auth.userId"); err != nil {
		t.Fatal(err)
	}
	srv := mongorpcapi.NewServer(testDB, engine, "", "")
	srv.SetWatchHeartbeat(200 * time.Millisecond)

	ctx, cancel := context.WithCancel(auth.WithPrincipal(context.Background(), &auth.Principal{Method: auth.MethodJWT, UserID: "alice"}))
	defer cancel()
	ws, _ := startWatch(t, srv, ctx, &mongorpcv1.WatchRequest{Database: "mongorpc_test", Collection: coll})
	initial := ws.waitFor(t, "initial token", func(r []*mongorpcv1.WatchResponse) bool { return len(r) > 0 })
	initialToken := string(initial[0].ResumeToken)

	// Only bob's documents change: alice sees no events, but her token moves.
	insertRaw(t, coll, bson.M{"owner": "bob"})
	insertRaw(t, coll, bson.M{"owner": "bob"})
	got := ws.waitFor(t, "a newer heartbeat token", func(r []*mongorpcv1.WatchResponse) bool {
		tok := lastToken(r)
		return len(r) > 1 && tok != nil && string(tok) != initialToken
	})
	if n := len(events(got)); n != 0 {
		t.Fatalf("alice received %d of bob's events", n)
	}

	insertRaw(t, coll, bson.M{"owner": "alice"})
	got = ws.waitFor(t, "alice's event", func(r []*mongorpcv1.WatchResponse) bool { return len(events(r)) == 1 })
	if owner := events(got)[0].FullDocument.GetFields()["owner"].GetStringValue(); owner != "alice" {
		t.Fatalf("got event for owner %q", owner)
	}
}

func TestWatch_RejectsBadStartPoints_Integration(t *testing.T) {
	cases := map[string]*mongorpcv1.ChangeStreamOptions{
		"malformed token":  {ResumeAfter: []byte("not bson")},
		"two start points": {ResumeAfter: mustToken(t), StartAfter: mustToken(t)},
	}
	for name, opts := range cases {
		t.Run(name, func(t *testing.T) {
			err := testServer.Watch(&mongorpcv1.WatchRequest{Database: "mongorpc_test", Collection: "watch_bad", Options: opts}, newWatchStream(context.Background()))
			if status.Code(err) != codes.InvalidArgument {
				t.Fatalf("got %v, want InvalidArgument", err)
			}
		})
	}
}

func TestWatch_OnlyMatchStagesForRuledCallers_Integration(t *testing.T) {
	engine, err := rules.NewEngine()
	if err != nil {
		t.Fatal(err)
	}
	srv := mongorpcapi.NewServer(testDB, engine, "", "")
	ctx := auth.WithPrincipal(context.Background(), &auth.Principal{Method: auth.MethodJWT, UserID: "mallory"})
	req := &mongorpcv1.WatchRequest{
		Database: "mongorpc_test", Collection: "watch_pipeline",
		Pipeline: []*mongorpcv1.PipelineStage{{StageType: &mongorpcv1.PipelineStage_Raw{Raw: &mongorpcv1.MapValue{}}}},
	}
	if err := srv.Watch(req, newWatchStream(ctx)); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("got %v, want InvalidArgument", err)
	}
}

func mustToken(t *testing.T) []byte {
	t.Helper()
	b, err := bson.Marshal(bson.M{"_data": "00"})
	if err != nil {
		t.Fatal(err)
	}
	return b
}
