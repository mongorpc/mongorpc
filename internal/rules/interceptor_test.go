package rules

import (
	"context"
	"fmt"
	"io"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"

	mongorpcv1 "github.com/mongorpc/mongorpc/gen/mongorpc/v1"
	"github.com/mongorpc/mongorpc/internal/auth"
)

func newTestEngine(t *testing.T, rules ...RuleConfig) *Engine {
	t.Helper()
	e, err := NewEngine()
	if err != nil {
		t.Fatal(err)
	}
	if err := e.LoadConfig(&Config{Rules: rules}); err != nil {
		t.Fatal(err)
	}
	return e
}

func callUnary(t *testing.T, e *Engine, ctx context.Context, method string, req interface{}) error {
	t.Helper()
	_, err := RulesInterceptor(e)(ctx, req, &grpc.UnaryServerInfo{FullMethod: method}, func(context.Context, interface{}) (interface{}, error) {
		return "ok", nil
	})
	return err
}

func wantCode(t *testing.T, err error, want codes.Code) {
	t.Helper()
	if got := status.Code(err); got != want {
		t.Fatalf("got %v (%v), want %v", got, err, want)
	}
}

const svc = "/mongorpc.v1.MongoRPC/"

// Every RPC in the service must have an explicit rules mapping.
func TestPlanChecks_EveryMethodMapped(t *testing.T) {
	sd, err := protoregistry.GlobalFiles.FindDescriptorByName("mongorpc.v1.MongoRPC")
	if err != nil {
		t.Fatal(err)
	}
	service, ok := sd.(protoreflect.ServiceDescriptor)
	if !ok {
		t.Fatalf("mongorpc.v1.MongoRPC is a %T, not a service", sd)
	}
	methods := service.Methods()
	if methods.Len() == 0 {
		t.Fatal("no methods found")
	}
	for i := 0; i < methods.Len(); i++ {
		m := methods.Get(i)
		mt, err := protoregistry.GlobalTypes.FindMessageByName(m.Input().FullName())
		if err != nil {
			t.Fatalf("%s: %v", m.Name(), err)
		}
		if _, ok := PlanChecks(svc+string(m.Name()), mt.New().Interface()); !ok {
			t.Errorf("method %s has no rules mapping", m.Name())
		}
	}
}

func TestRulesInterceptor_DeniesUnmappedMethods(t *testing.T) {
	e := newTestEngine(t, RuleConfig{Path: "*/*", Operation: "read", Allow: "true"})

	// Unknown method on the service.
	wantCode(t, callUnary(t, e, context.Background(), svc+"Unknown", &mongorpcv1.GetDocumentRequest{Database: "d", Collection: "c"}), codes.PermissionDenied)
	// Unknown service.
	wantCode(t, callUnary(t, e, context.Background(), "/other.Service/Get", &mongorpcv1.GetDocumentRequest{Database: "d", Collection: "c"}), codes.PermissionDenied)
	// A request type sent on a method it does not belong to.
	wantCode(t, callUnary(t, e, context.Background(), svc+"DropDatabase", &mongorpcv1.GetDocumentRequest{Database: "d", Collection: "c"}), codes.PermissionDenied)
	// Missing database no longer skips the check.
	wantCode(t, callUnary(t, newTestEngine(t), context.Background(), svc+"ListDocuments", &mongorpcv1.ListDocumentsRequest{}), codes.PermissionDenied)
	// Infrastructure services pass through.
	if err := callUnary(t, e, context.Background(), "/grpc.health.v1.Health/Check", nil); err != nil {
		t.Fatalf("health check: %v", err)
	}
}

func TestRulesInterceptor_IgnoresSpoofedIdentityHeaders(t *testing.T) {
	e := newTestEngine(t,
		RuleConfig{Path: "*/*", Operation: "delete", Allow: `auth.isAdmin == true || auth.userId == "alice"`},
	)
	ctx := metadata.NewIncomingContext(context.Background(), metadata.Pairs(
		"x-is-admin", "true",
		"x-user-id", "alice",
		"x-user-email", "alice@example.com",
	))
	req := &mongorpcv1.DeleteDocumentRequest{Database: "d", Collection: "c", Id: &mongorpcv1.ObjectId{Hex: "abc"}}
	wantCode(t, callUnary(t, e, ctx, svc+"DeleteDocument", req), codes.PermissionDenied)

	// The same request from a verified principal is allowed.
	ctx = auth.WithPrincipal(context.Background(), &auth.Principal{Method: auth.MethodJWT, UserID: "alice"})
	if err := callUnary(t, e, ctx, svc+"DeleteDocument", req); err != nil {
		t.Fatalf("verified alice: %v", err)
	}
}

func TestRulesInterceptor_VerifiedAdminBypassesRules(t *testing.T) {
	e := newTestEngine(t) // deny everything
	ctx := auth.WithPrincipal(context.Background(), &auth.Principal{Method: auth.MethodAdminKey, IsAdmin: true})
	if err := callUnary(t, e, ctx, svc+"DropCollection", &mongorpcv1.DropCollectionRequest{Database: "d", Collection: "c"}); err != nil {
		t.Fatalf("admin: %v", err)
	}
	// An API key alone is not admin.
	ctx = auth.WithPrincipal(context.Background(), &auth.Principal{Method: auth.MethodAPIKey})
	wantCode(t, callUnary(t, e, ctx, svc+"DropCollection", &mongorpcv1.DropCollectionRequest{Database: "d", Collection: "c"}), codes.PermissionDenied)
}

func TestRulesInterceptor_PassesClaimsAndDocumentID(t *testing.T) {
	e := newTestEngine(t, RuleConfig{
		Path: "d/c", Operation: "read",
		Allow: `request.documentId == "doc1" && auth.claims.tenant == "acme" && auth.email == "a@acme.io"`,
	})
	ctx := auth.WithPrincipal(context.Background(), &auth.Principal{
		Method: auth.MethodJWT, UserID: "u", Email: "a@acme.io",
		Claims: map[string]interface{}{"tenant": "acme"},
	})
	if err := callUnary(t, e, ctx, svc+"GetDocument", &mongorpcv1.GetDocumentRequest{Database: "d", Collection: "c", Id: &mongorpcv1.ObjectId{Hex: "doc1"}}); err != nil {
		t.Fatalf("expected allow: %v", err)
	}
	wantCode(t, callUnary(t, e, ctx, svc+"GetDocument", &mongorpcv1.GetDocumentRequest{Database: "d", Collection: "c", Id: &mongorpcv1.ObjectId{Hex: "doc2"}}), codes.PermissionDenied)
}

// RPCs that used to fall through extractOperation unchecked.
func TestRulesInterceptor_PreviouslyUncheckedRPCs(t *testing.T) {
	// Only create is allowed.
	e := newTestEngine(t, RuleConfig{Path: "*/*", Operation: "create", Allow: "true"})
	ctx := context.Background()

	denied := map[string]interface{}{
		"CountDocuments":    &mongorpcv1.CountDocumentsRequest{Database: "d", Collection: "c"},
		"Distinct":          &mongorpcv1.DistinctRequest{Database: "d", Collection: "c"},
		"FindOneAndUpdate":  &mongorpcv1.FindOneAndUpdateRequest{Database: "d", Collection: "c"},
		"FindOneAndReplace": &mongorpcv1.FindOneAndReplaceRequest{Database: "d", Collection: "c"},
		"FindOneAndDelete":  &mongorpcv1.FindOneAndDeleteRequest{Database: "d", Collection: "c"},
		"DropCollection":    &mongorpcv1.DropCollectionRequest{Database: "d", Collection: "c"},
		"DropDatabase":      &mongorpcv1.DropDatabaseRequest{Database: "d"},
		"DropIndex":         &mongorpcv1.DropIndexRequest{Database: "d", Collection: "c"},
		"RenameCollection":  &mongorpcv1.RenameCollectionRequest{Database: "d", Collection: "c", NewName: "x"},
		"ListDatabases":     &mongorpcv1.ListDatabasesRequest{},
		"BulkWrite": &mongorpcv1.BulkWriteRequest{BulkWrite: &mongorpcv1.BulkWrite{
			Database: "d", Collection: "c",
			Operations: []*mongorpcv1.BulkWriteOperation{
				{Operation: &mongorpcv1.BulkWriteOperation_Insert{Insert: &mongorpcv1.InsertOperation{}}},
				{Operation: &mongorpcv1.BulkWriteOperation_Delete{Delete: &mongorpcv1.DeleteOperation{}}},
			},
		}},
	}
	for method, req := range denied {
		t.Run(method, func(t *testing.T) {
			wantCode(t, callUnary(t, e, ctx, svc+method, req), codes.PermissionDenied)
		})
	}

	// A bulk write made only of inserts is allowed by the create rule.
	insertsOnly := &mongorpcv1.BulkWriteRequest{BulkWrite: &mongorpcv1.BulkWrite{
		Database: "d", Collection: "c",
		Operations: []*mongorpcv1.BulkWriteOperation{
			{Operation: &mongorpcv1.BulkWriteOperation_Insert{Insert: &mongorpcv1.InsertOperation{}}},
		},
	}}
	if err := callUnary(t, e, ctx, svc+"BulkWrite", insertsOnly); err != nil {
		t.Fatalf("inserts-only bulk write: %v", err)
	}
}

func TestRulesInterceptor_InsertManyChecksEveryDocument(t *testing.T) {
	e := newTestEngine(t, RuleConfig{Path: "d/c", Operation: "create", Allow: `incoming.owner == auth.userId`})
	ctx := auth.WithPrincipal(context.Background(), &auth.Principal{Method: auth.MethodJWT, UserID: "u1"})
	doc := func(owner string) *mongorpcv1.Document {
		return &mongorpcv1.Document{Fields: map[string]*mongorpcv1.Value{
			"owner": {ValueType: &mongorpcv1.Value_StringValue{StringValue: owner}},
		}}
	}
	ok := &mongorpcv1.InsertManyRequest{Database: "d", Collection: "c", Documents: []*mongorpcv1.Document{doc("u1"), doc("u1")}}
	if err := callUnary(t, e, ctx, svc+"InsertMany", ok); err != nil {
		t.Fatalf("own documents: %v", err)
	}
	bad := &mongorpcv1.InsertManyRequest{Database: "d", Collection: "c", Documents: []*mongorpcv1.Document{doc("u1"), doc("u2")}}
	wantCode(t, callUnary(t, e, ctx, svc+"InsertMany", bad), codes.PermissionDenied)
}

func TestRulesInterceptor_AggregateChecksReferencedCollections(t *testing.T) {
	e := newTestEngine(t, RuleConfig{Path: "d/public", Operation: "read", Allow: "true"})
	ctx := context.Background()
	agg := func(stages ...*mongorpcv1.PipelineStage) *mongorpcv1.AggregateRequest {
		return &mongorpcv1.AggregateRequest{Pipeline: &mongorpcv1.AggregationPipeline{Database: "d", Collection: "public", Stages: stages}}
	}

	if err := callUnary(t, e, ctx, svc+"Aggregate", agg()); err != nil {
		t.Fatalf("plain aggregate: %v", err)
	}
	lookup := &mongorpcv1.PipelineStage{StageType: &mongorpcv1.PipelineStage_Lookup{Lookup: &mongorpcv1.LookupStage{From: "secrets"}}}
	wantCode(t, callUnary(t, e, ctx, svc+"Aggregate", agg(lookup)), codes.PermissionDenied)
	out := &mongorpcv1.PipelineStage{StageType: &mongorpcv1.PipelineStage_Out{Out: &mongorpcv1.OutStage{Collection: "public"}}}
	wantCode(t, callUnary(t, e, ctx, svc+"Aggregate", agg(out)), codes.PermissionDenied)
	raw := &mongorpcv1.PipelineStage{StageType: &mongorpcv1.PipelineStage_Raw{Raw: &mongorpcv1.MapValue{}}}
	wantCode(t, callUnary(t, e, ctx, svc+"Aggregate", agg(raw)), codes.PermissionDenied)
}

// fakeStream delivers queued messages to RecvMsg.
type fakeStream struct {
	grpc.ServerStream
	ctx  context.Context
	msgs []*mongorpcv1.RunQueryRequest
}

func (f *fakeStream) Context() context.Context { return f.ctx }
func (f *fakeStream) RecvMsg(m interface{}) error {
	if len(f.msgs) == 0 {
		return io.EOF
	}
	dst, ok := m.(*mongorpcv1.RunQueryRequest)
	if !ok {
		return fmt.Errorf("unexpected message type %T", m)
	}
	dst.Query = f.msgs[0].Query
	f.msgs = f.msgs[1:]
	return nil
}

func TestStreamRulesInterceptor_Enforces(t *testing.T) {
	e := newTestEngine(t, RuleConfig{Path: "d/public", Operation: "read", Allow: "true"})
	run := func(coll string) error {
		ss := &fakeStream{ctx: context.Background(), msgs: []*mongorpcv1.RunQueryRequest{{Query: &mongorpcv1.Query{Database: "d", Collection: coll}}}}
		handlerRan := false
		err := StreamRulesInterceptor(e)(nil, ss, &grpc.StreamServerInfo{FullMethod: svc + "RunQuery", IsServerStream: true}, func(_ interface{}, s grpc.ServerStream) error {
			var req mongorpcv1.RunQueryRequest
			if err := s.RecvMsg(&req); err != nil {
				return err
			}
			handlerRan = true
			return nil
		})
		if err == nil && !handlerRan {
			t.Fatal("handler did not run")
		}
		return err
	}
	if err := run("public"); err != nil {
		t.Fatalf("public: %v", err)
	}
	wantCode(t, run("private"), codes.PermissionDenied)
}

func TestRulesInterceptor_PerDocumentReads(t *testing.T) {
	e := newTestEngine(t, RuleConfig{Path: "d/c", Operation: "read", Allow: "existing.owner == auth.userId"})
	ctx := auth.WithPrincipal(context.Background(), &auth.Principal{Method: auth.MethodJWT, UserID: "alice"})

	// Document reads are left to the handler, which checks each document.
	for method, req := range map[string]interface{}{
		"GetDocument":   &mongorpcv1.GetDocumentRequest{Database: "d", Collection: "c", Id: &mongorpcv1.ObjectId{Hex: "x"}},
		"ListDocuments": &mongorpcv1.ListDocumentsRequest{Database: "d", Collection: "c"},
	} {
		if err := callUnary(t, e, ctx, svc+method, req); err != nil {
			t.Fatalf("%s: %v", method, err)
		}
	}
	// Aggregate-style reads have no document to decide on: denied, not an internal error.
	wantCode(t, callUnary(t, e, ctx, svc+"CountDocuments", &mongorpcv1.CountDocumentsRequest{Database: "d", Collection: "c"}), codes.PermissionDenied)
}

func TestRulesInterceptor_DocumentIndependentReadRuleStillDeniesEarly(t *testing.T) {
	e := newTestEngine(t, RuleConfig{Path: "d/c", Operation: "read", Allow: "auth.userId != ''"})
	wantCode(t, callUnary(t, e, context.Background(), svc+"ListDocuments", &mongorpcv1.ListDocumentsRequest{Database: "d", Collection: "c"}), codes.PermissionDenied)
}

func TestRulesInterceptor_PerDocumentWrites(t *testing.T) {
	e := newTestEngine(t,
		RuleConfig{Path: "d/c", Operation: "update", Allow: "existing.owner == auth.userId"},
		RuleConfig{Path: "d/c", Operation: "delete", Allow: "existing.owner == auth.userId"},
	)
	ctx := auth.WithPrincipal(context.Background(), &auth.Principal{Method: auth.MethodJWT, UserID: "bob"})

	// Updates and deletes by id or filter are left to the handler, which
	// checks the rule against each stored document.
	for method, req := range map[string]interface{}{
		"UpdateDocument": &mongorpcv1.UpdateDocumentRequest{Database: "d", Collection: "c", Id: &mongorpcv1.ObjectId{Hex: "x"}},
		"DeleteDocument": &mongorpcv1.DeleteDocumentRequest{Database: "d", Collection: "c", Id: &mongorpcv1.ObjectId{Hex: "x"}},
		"UpdateMany":     &mongorpcv1.UpdateManyRequest{Database: "d", Collection: "c"},
		"DeleteMany":     &mongorpcv1.DeleteManyRequest{Database: "d", Collection: "c"},
	} {
		if err := callUnary(t, e, ctx, svc+method, req); err != nil {
			t.Fatalf("%s: %v", method, err)
		}
	}
	// Writes the server cannot check per document are denied, not an internal error.
	wantCode(t, callUnary(t, e, ctx, svc+"FindOneAndDelete", &mongorpcv1.FindOneAndDeleteRequest{Database: "d", Collection: "c"}), codes.PermissionDenied)
	wantCode(t, callUnary(t, e, ctx, svc+"BulkWrite", &mongorpcv1.BulkWriteRequest{BulkWrite: &mongorpcv1.BulkWrite{Database: "d", Collection: "c",
		Operations: []*mongorpcv1.BulkWriteOperation{{Operation: &mongorpcv1.BulkWriteOperation_Delete{Delete: &mongorpcv1.DeleteOperation{}}}}}}), codes.PermissionDenied)
}

func TestRulesInterceptor_DocumentIndependentWriteRuleStillDeniesEarly(t *testing.T) {
	e := newTestEngine(t, RuleConfig{Path: "d/c", Operation: "delete", Allow: "auth.userId != ''"})
	wantCode(t, callUnary(t, e, context.Background(), svc+"DeleteDocument", &mongorpcv1.DeleteDocumentRequest{Database: "d", Collection: "c", Id: &mongorpcv1.ObjectId{Hex: "x"}}), codes.PermissionDenied)
}
