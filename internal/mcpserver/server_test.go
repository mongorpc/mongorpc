package mcpserver

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/golang-jwt/jwt/v5"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/grpc"

	mongorpcv1 "github.com/mongorpc/mongorpc/gen/mongorpc/v1"
	"github.com/mongorpc/mongorpc/internal/middleware"
	"github.com/mongorpc/mongorpc/internal/rules"
	"github.com/mongorpc/mongorpc/internal/transport"
)

const testSecret = "test-secret"

// fakeDB is a MongoRPC service backed by a fixed set of documents. It
// records the last request each method received.
type fakeDB struct {
	mongorpcv1.UnimplementedMongoRPCServer

	mu   sync.Mutex
	docs []*mongorpcv1.Document
	last map[string]any
}

func (f *fakeDB) record(method string, req any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.last == nil {
		f.last = map[string]any{}
	}
	f.last[method] = req
}

func (f *fakeDB) lastReq(method string) any {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.last[method]
}

func (f *fakeDB) RunQuery(req *mongorpcv1.RunQueryRequest, stream mongorpcv1.MongoRPC_RunQueryServer) error {
	f.record("RunQuery", req)
	n := int64(len(f.docs))
	if l := req.GetQuery().GetLimit(); l != nil && l.Value < n {
		n = l.Value
	}
	for _, d := range f.docs[:n] {
		if err := stream.Send(&mongorpcv1.RunQueryResponse{Document: d}); err != nil {
			return err
		}
	}
	return nil
}

func (f *fakeDB) Aggregate(req *mongorpcv1.AggregateRequest, stream mongorpcv1.MongoRPC_AggregateServer) error {
	f.record("Aggregate", req)
	for _, d := range f.docs {
		if err := stream.Send(&mongorpcv1.AggregateResponse{Document: d}); err != nil {
			return err
		}
	}
	return nil
}

func (f *fakeDB) CountDocuments(_ context.Context, req *mongorpcv1.CountDocumentsRequest) (*mongorpcv1.CountDocumentsResponse, error) {
	f.record("CountDocuments", req)
	return &mongorpcv1.CountDocumentsResponse{Count: int64(len(f.docs))}, nil
}

func (f *fakeDB) ListCollections(_ context.Context, req *mongorpcv1.ListCollectionsRequest) (*mongorpcv1.ListCollectionsResponse, error) {
	f.record("ListCollections", req)
	return &mongorpcv1.ListCollectionsResponse{Collections: []*mongorpcv1.CollectionInfo{{Name: "items"}, {Name: "audit"}}}, nil
}

func (f *fakeDB) InsertMany(_ context.Context, req *mongorpcv1.InsertManyRequest) (*mongorpcv1.InsertManyResponse, error) {
	f.record("InsertMany", req)
	resp := &mongorpcv1.InsertManyResponse{WriteResult: &mongorpcv1.WriteResult{InsertedCount: int64(len(req.GetDocuments()))}}
	for range req.GetDocuments() {
		resp.InsertedIds = append(resp.InsertedIds, &mongorpcv1.ObjectId{Hex: "65a000000000000000000001"})
	}
	return resp, nil
}

func (f *fakeDB) UpdateMany(_ context.Context, req *mongorpcv1.UpdateManyRequest) (*mongorpcv1.UpdateManyResponse, error) {
	f.record("UpdateMany", req)
	return &mongorpcv1.UpdateManyResponse{WriteResult: &mongorpcv1.WriteResult{MatchedCount: 2, ModifiedCount: 2}}, nil
}

func (f *fakeDB) DeleteMany(_ context.Context, req *mongorpcv1.DeleteManyRequest) (*mongorpcv1.DeleteManyResponse, error) {
	f.record("DeleteMany", req)
	return &mongorpcv1.DeleteManyResponse{WriteResult: &mongorpcv1.WriteResult{DeletedCount: 1}}, nil
}

func strVal(s string) *mongorpcv1.Value {
	return &mongorpcv1.Value{ValueType: &mongorpcv1.Value_StringValue{StringValue: s}}
}

type env struct {
	db  *fakeDB
	url string
}

// newEnv serves the MCP endpoint backed by fakeDB, behind the real
// authentication and rules interceptors.
func newEnv(t *testing.T, allowWrites bool, maxResults int, ruleConfigs ...rules.RuleConfig) *env {
	t.Helper()
	engine, err := rules.NewEngine()
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.LoadConfig(&rules.Config{Rules: ruleConfigs}); err != nil {
		t.Fatal(err)
	}
	authConfig := &middleware.AuthConfig{JWTSecret: testSecret}

	local := transport.NewLocalChannel()
	registrar := transport.NewRegistrar(local,
		[]grpc.UnaryServerInterceptor{middleware.AuthInterceptor(authConfig), rules.RulesInterceptor(engine)},
		[]grpc.StreamServerInterceptor{middleware.StreamAuthInterceptor(authConfig), rules.StreamRulesInterceptor(engine)},
	)
	db := &fakeDB{docs: []*mongorpcv1.Document{
		{Id: &mongorpcv1.ObjectId{Hex: "65a000000000000000000001"}, Fields: map[string]*mongorpcv1.Value{"name": strVal("one")}},
		{Id: &mongorpcv1.ObjectId{Hex: "65a000000000000000000002"}, Fields: map[string]*mongorpcv1.Value{"name": strVal("two")}},
		{Id: &mongorpcv1.ObjectId{Hex: "65a000000000000000000003"}, Fields: map[string]*mongorpcv1.Value{"name": strVal("three")}},
	}}
	mongorpcv1.RegisterMongoRPCServer(registrar, db)

	srv := New(Config{
		Conn:            local,
		Auth:            middleware.NewAuthenticator(authConfig),
		DefaultDatabase: "app",
		AllowWrites:     allowWrites,
		MaxResults:      maxResults,
		Version:         "test",
	})
	ts := httptest.NewServer(transport.NewHandler(connect.NewServer(), nil, transport.Route{Pattern: Path, Handler: srv.Handler()}))
	t.Cleanup(ts.Close)
	return &env{db: db, url: ts.URL + Path}
}

func token(t *testing.T, sub string, admin bool) string {
	t.Helper()
	claims := jwt.MapClaims{"sub": sub, "exp": time.Now().Add(time.Hour).Unix()}
	if admin {
		claims["admin"] = true
	}
	s, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString([]byte(testSecret))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

type bearer struct {
	token string
	next  http.RoundTripper
}

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.token)
	return b.next.RoundTrip(r)
}

func dial(t *testing.T, e *env, tok string) *mcp.ClientSession {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint:   e.url,
		HTTPClient: &http.Client{Transport: bearer{token: tok, next: http.DefaultTransport}},
	}, nil)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session
}

func call(t *testing.T, s *mcp.ClientSession, name string, args map[string]any) *mcp.CallToolResult {
	t.Helper()
	res, err := s.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return res
}

func text(res *mcp.CallToolResult) string {
	var b strings.Builder
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			b.WriteString(tc.Text)
		}
	}
	return b.String()
}

func structured(t *testing.T, res *mcp.CallToolResult, into any) {
	t.Helper()
	if res.IsError {
		t.Fatalf("tool error: %s", text(res))
	}
	b, err := json.Marshal(res.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, into); err != nil {
		t.Fatalf("decode %s: %v", b, err)
	}
}

func wantDenied(t *testing.T, res *mcp.CallToolResult) {
	t.Helper()
	if !res.IsError || !strings.Contains(text(res), "PermissionDenied") {
		t.Fatalf("want permission denied, got isError=%v %q", res.IsError, text(res))
	}
}

var aliceReads = rules.RuleConfig{Path: "app/items", Operation: "read", Allow: `auth.userId == "alice"`}

func TestUnauthenticatedGets401(t *testing.T) {
	e := newEnv(t, false, 0, aliceReads)
	body := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"x","version":"1"}}}`
	for name, auth := range map[string]string{"none": "", "bad token": "Bearer nope"} {
		req, _ := http.NewRequest(http.MethodPost, e.url, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("%s: status %d, want 401", name, resp.StatusCode)
		}
		if !strings.HasPrefix(resp.Header.Get("WWW-Authenticate"), "Bearer") {
			t.Errorf("%s: missing WWW-Authenticate challenge", name)
		}
	}
}

func toolNames(t *testing.T, s *mcp.ClientSession) []string {
	t.Helper()
	res, err := s.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tool := range res.Tools {
		names = append(names, tool.Name)
	}
	sort.Strings(names)
	return names
}

func TestToolList(t *testing.T) {
	ro := toolNames(t, dial(t, newEnv(t, false, 0), token(t, "alice", false)))
	if got, want := strings.Join(ro, ","), "aggregate,count,find,list_collections"; got != want {
		t.Errorf("read-only tools = %s, want %s", got, want)
	}
	rw := toolNames(t, dial(t, newEnv(t, true, 0), token(t, "alice", false)))
	if got, want := strings.Join(rw, ","), "aggregate,count,delete_documents,find,insert_documents,list_collections,update_documents"; got != want {
		t.Errorf("read-write tools = %s, want %s", got, want)
	}
}

func TestFindEnforcesRules(t *testing.T) {
	e := newEnv(t, false, 0, aliceReads)

	alice := dial(t, e, token(t, "alice", false))
	var out documentsOut
	structured(t, call(t, alice, "find", map[string]any{
		"collection": "items",
		"filter":     map[string]any{"age": map[string]any{"$gte": 21}, "_id": map[string]any{"$oid": "65a000000000000000000001"}},
		"sort":       map[string]any{"name": -1},
	}), &out)
	if len(out.Documents) != 3 || out.Truncated {
		t.Fatalf("got %d documents (truncated=%v), want 3", len(out.Documents), out.Truncated)
	}
	if out.Documents[0]["name"] != "one" {
		t.Errorf("first document = %v", out.Documents[0])
	}

	q := e.db.lastReq("RunQuery").(*mongorpcv1.RunQueryRequest).GetQuery()
	if q.GetDatabase() != "app" || q.GetCollection() != "items" {
		t.Errorf("query target = %s/%s", q.GetDatabase(), q.GetCollection())
	}
	raw := q.GetFilter().GetRaw().GetFields()
	if raw["_id"].GetObjectIdValue().GetHex() != "65a000000000000000000001" {
		t.Errorf("$oid not converted: %v", raw["_id"])
	}
	if raw["age"].GetMapValue().GetFields()["$gte"].GetInt32Value() != 21 {
		t.Errorf("number not converted to int32: %v", raw["age"])
	}
	if s := q.GetSort(); len(s) != 1 || s[0].GetDirection() != mongorpcv1.SortDirection_DESCENDING {
		t.Errorf("sort = %v", s)
	}

	bob := dial(t, e, token(t, "bob", false))
	wantDenied(t, call(t, bob, "find", map[string]any{"collection": "items"}))
	wantDenied(t, call(t, bob, "count", map[string]any{"collection": "items"}))
	// Alice's rule covers app/items only.
	wantDenied(t, call(t, alice, "find", map[string]any{"collection": "secrets"}))
}

func TestFindTruncates(t *testing.T) {
	e := newEnv(t, false, 2, aliceReads)
	alice := dial(t, e, token(t, "alice", false))
	var out documentsOut
	structured(t, call(t, alice, "find", map[string]any{"collection": "items", "limit": 50}), &out)
	if len(out.Documents) != 2 || !out.Truncated {
		t.Fatalf("got %d documents (truncated=%v), want 2 truncated", len(out.Documents), out.Truncated)
	}
	if l := e.db.lastReq("RunQuery").(*mongorpcv1.RunQueryRequest).GetQuery().GetLimit().GetValue(); l != 3 {
		t.Errorf("query limit = %d, want max+1 = 3", l)
	}

	structured(t, call(t, alice, "aggregate", map[string]any{"collection": "items", "pipeline": []any{}}), &out)
	if len(out.Documents) != 2 || !out.Truncated {
		t.Fatalf("aggregate: got %d documents (truncated=%v), want 2 truncated", len(out.Documents), out.Truncated)
	}
}

func TestAggregate(t *testing.T) {
	e := newEnv(t, false, 0, aliceReads)
	alice := dial(t, e, token(t, "alice", false))

	var out documentsOut
	structured(t, call(t, alice, "aggregate", map[string]any{
		"collection": "items",
		"pipeline": []any{
			map[string]any{"$match": map[string]any{"status": "open"}},
			map[string]any{"$sort": map[string]any{"name": 1}},
			map[string]any{"$limit": 10},
		},
	}), &out)
	stages := e.db.lastReq("Aggregate").(*mongorpcv1.AggregateRequest).GetPipeline().GetStages()
	if len(stages) != 3 || stages[0].GetMatch() == nil || stages[1].GetSort() == nil || stages[2].GetLimit().GetLimit() != 10 {
		t.Fatalf("stages not typed: %v", stages)
	}

	// A raw stage ($group) cannot be scoped to a collection, so the rules
	// require admin for it.
	group := map[string]any{"collection": "items", "pipeline": []any{
		map[string]any{"$group": map[string]any{"_id": "$status", "n": map[string]any{"$sum": 1}}},
	}}
	wantDenied(t, call(t, alice, "aggregate", group))
	admin := dial(t, e, token(t, "root", true))
	structured(t, call(t, admin, "aggregate", group), &out)

	// $lookup into a collection Alice cannot read is denied too.
	wantDenied(t, call(t, alice, "aggregate", map[string]any{"collection": "items", "pipeline": []any{
		map[string]any{"$lookup": map[string]any{"from": "secrets", "localField": "a", "foreignField": "b", "as": "c"}},
	}}))
}

func TestJavaScriptOperatorsRefused(t *testing.T) {
	e := newEnv(t, false, 0)
	admin := dial(t, e, token(t, "root", true))
	for _, args := range []map[string]any{
		{"collection": "items", "filter": map[string]any{"$where": "sleep(10000)"}},
		{"collection": "items", "filter": map[string]any{"$or": []any{map[string]any{"$where": "true"}}}},
	} {
		res := call(t, admin, "find", args)
		if !res.IsError || !strings.Contains(text(res), "$where") {
			t.Errorf("want $where refused, got %q", text(res))
		}
	}
	res := call(t, admin, "aggregate", map[string]any{"collection": "items", "pipeline": []any{
		map[string]any{"$group": map[string]any{"_id": nil, "x": map[string]any{"$accumulator": map[string]any{}}}},
	}})
	if !res.IsError || !strings.Contains(text(res), "$accumulator") {
		t.Errorf("want $accumulator refused, got %q", text(res))
	}
	if e.db.lastReq("RunQuery") != nil || e.db.lastReq("Aggregate") != nil {
		t.Error("refused call reached the database")
	}
}

func TestListCollectionsNeedsAdmin(t *testing.T) {
	e := newEnv(t, false, 0, aliceReads)
	wantDenied(t, call(t, dial(t, e, token(t, "alice", false)), "list_collections", nil))

	var out listCollectionsOut
	structured(t, call(t, dial(t, e, token(t, "root", true)), "list_collections", map[string]any{"database": "other"}), &out)
	if out.Database != "other" || strings.Join(out.Collections, ",") != "audit,items" {
		t.Errorf("got %+v", out)
	}
}

func TestWrites(t *testing.T) {
	e := newEnv(t, true, 0,
		rules.RuleConfig{Path: "app/items", Operation: "create", Allow: `auth.userId == "alice" && incoming.owner == auth.userId`},
		rules.RuleConfig{Path: "app/items", Operation: "update", Allow: `auth.userId == "alice"`},
		rules.RuleConfig{Path: "app/items", Operation: "delete", Allow: `false`},
	)
	alice := dial(t, e, token(t, "alice", false))

	var ins insertOut
	structured(t, call(t, alice, "insert_documents", map[string]any{
		"collection": "items",
		"documents":  []any{map[string]any{"owner": "alice", "qty": 2.5}},
	}), &ins)
	if ins.InsertedCount != 1 || len(ins.InsertedIDs) != 1 {
		t.Errorf("insert result %+v", ins)
	}
	doc := e.db.lastReq("InsertMany").(*mongorpcv1.InsertManyRequest).GetDocuments()[0]
	if doc.GetFields()["qty"].GetDoubleValue() != 2.5 {
		t.Errorf("qty = %v", doc.GetFields()["qty"])
	}

	// The create rule sees the incoming document.
	wantDenied(t, call(t, alice, "insert_documents", map[string]any{
		"collection": "items",
		"documents":  []any{map[string]any{"owner": "mallory"}},
	}))

	var w writeOut
	structured(t, call(t, alice, "update_documents", map[string]any{
		"collection": "items",
		"filter":     map[string]any{},
		"update":     map[string]any{"$set": map[string]any{"done": true}, "$inc": map[string]any{"n": 1}, "$unset": []any{"tmp"}},
	}), &w)
	if w.ModifiedCount != 2 {
		t.Errorf("update result %+v", w)
	}
	ops := e.db.lastReq("UpdateMany").(*mongorpcv1.UpdateManyRequest).GetUpdate().GetOperators()
	if !ops.GetSet()["done"].GetBooleanValue() || ops.GetInc()["n"].GetInt32Value() != 1 || len(ops.GetUnset()) != 1 {
		t.Errorf("update operators = %v", ops)
	}

	res := call(t, alice, "update_documents", map[string]any{
		"collection": "items", "filter": map[string]any{}, "update": map[string]any{"$push": map[string]any{"a": 1}},
	})
	if !res.IsError || !strings.Contains(text(res), "$push") {
		t.Errorf("want unsupported operator error, got %q", text(res))
	}

	wantDenied(t, call(t, alice, "delete_documents", map[string]any{"collection": "items", "filter": map[string]any{}}))

	// delete_documents requires an explicit filter.
	res = call(t, alice, "delete_documents", map[string]any{"collection": "items"})
	if !res.IsError {
		t.Error("delete without filter was accepted")
	}
}

func TestOutputConversion(t *testing.T) {
	got := fromDocument(&mongorpcv1.Document{
		Id: &mongorpcv1.ObjectId{Hex: "65a000000000000000000009"},
		Fields: map[string]*mongorpcv1.Value{
			"n":    {ValueType: &mongorpcv1.Value_Int64Value{Int64Value: 7}},
			"tags": {ValueType: &mongorpcv1.Value_ArrayValue{ArrayValue: &mongorpcv1.ArrayValue{Values: []*mongorpcv1.Value{strVal("a")}}}},
			"dec":  {ValueType: &mongorpcv1.Value_Decimal128Value{Decimal128Value: &mongorpcv1.Decimal128{Value: "1.10"}}},
			"nil":  {ValueType: &mongorpcv1.Value_NullValue{}},
		},
	})
	b, _ := json.Marshal(got)
	want := `{"_id":{"$oid":"65a000000000000000000009"},"dec":{"$numberDecimal":"1.10"},"n":7,"nil":null,"tags":["a"]}`
	if string(b) != want {
		t.Errorf("got %s\nwant %s", b, want)
	}
}

func TestNumberConversion(t *testing.T) {
	for in, want := range map[float64]string{
		1:           "int32",
		-2147483649: "int64",
		1.5:         "double",
		1 << 60:     "double",
	} {
		v := numberValue(in)
		var got string
		switch v.GetValueType().(type) {
		case *mongorpcv1.Value_Int32Value:
			got = "int32"
		case *mongorpcv1.Value_Int64Value:
			got = "int64"
		case *mongorpcv1.Value_DoubleValue:
			got = "double"
		}
		if got != want {
			t.Errorf("numberValue(%v) = %s, want %s", in, got, want)
		}
	}
}
