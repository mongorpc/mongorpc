// Package mcpserver exposes MongoDB to AI agents as a Model Context
// Protocol (MCP) server over the stateless Streamable HTTP transport.
//
// Every tool call is made through the MongoRPC service itself, over an
// in-process channel that runs the same interceptor chain as network
// calls. Authentication, security rules, rate limiting, validation,
// logging and the circuit breaker therefore apply to agents exactly as
// they apply to SDK clients: an agent holding a user's JWT can read and
// write only what that user's rules allow.
package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/wrapperspb"

	mongorpcv1 "github.com/mongorpc/mongorpc/gen/mongorpc/v1"
	"github.com/mongorpc/mongorpc/internal/middleware"
	"github.com/mongorpc/mongorpc/internal/oauth"
)

// Path is where the MCP endpoint is served.
const Path = "/mcp"

const (
	defaultMaxResults = 100
	hardMaxResults    = 1000
)

// forwardedHeaders are the HTTP request headers passed on to the MongoRPC
// service as gRPC metadata: credentials, and the headers that rate
// limiting and logging key on.
var forwardedHeaders = []string{
	"authorization",
	"x-api-key",
	"x-admin-key",
	"x-admin-secret",
	"x-client-id",
	"x-forwarded-for",
	"x-request-id",
}

// Config configures the MCP endpoint.
type Config struct {
	// Conn reaches the MongoRPC service through its interceptor chain,
	// normally a transport.LocalChannel registered behind the Registrar.
	Conn grpc.ClientConnInterface
	// Auth verifies credentials before any MCP message is processed, so
	// unauthenticated callers get HTTP 401 rather than a tool list.
	Auth *middleware.Authenticator
	// OAuth, when set, makes authentication failures carry an RFC 9728
	// challenge that points MCP clients at the protected resource metadata,
	// so they can find the authorization server and sign the user in. It
	// should be the verifier Auth uses.
	OAuth *oauth.Verifier
	// DefaultDatabase is used when a tool call names no database.
	DefaultDatabase string
	// AllowWrites registers the insert, update and delete tools. Rules
	// still decide whether each write is allowed.
	AllowWrites bool
	// MaxResults caps the documents a find or aggregate call returns.
	// Zero means 100; values above 1000 are lowered to 1000.
	MaxResults int
	// Version is reported to clients as the server version.
	Version string
}

// Server is an MCP server backed by the MongoRPC service.
type Server struct {
	cfg    Config
	client mongorpcv1.MongoRPCClient
	mcp    *mcp.Server
}

// New returns an MCP server for cfg.
func New(cfg Config) *Server {
	if cfg.MaxResults <= 0 {
		cfg.MaxResults = defaultMaxResults
	}
	if cfg.MaxResults > hardMaxResults {
		cfg.MaxResults = hardMaxResults
	}
	if cfg.Version == "" {
		cfg.Version = "dev"
	}
	s := &Server{cfg: cfg, client: mongorpcv1.NewMongoRPCClient(cfg.Conn)}
	s.mcp = mcp.NewServer(&mcp.Implementation{
		Name:    "mongorpc",
		Title:   "MongoRPC",
		Version: cfg.Version,
	}, &mcp.ServerOptions{Instructions: s.instructions()})
	s.addTools()
	return s
}

func (s *Server) instructions() string {
	var b strings.Builder
	b.WriteString("Tools for querying a MongoDB deployment through MongoRPC. ")
	b.WriteString("Filters, sorts and pipeline stages use MongoDB query syntax as JSON; write ObjectIds as {\"$oid\": \"<hex>\"}. ")
	fmt.Fprintf(&b, "Calls that omit database use %q. ", s.cfg.DefaultDatabase)
	fmt.Fprintf(&b, "find and aggregate return at most %d documents; narrow the filter or page with skip when truncated is true. ", s.cfg.MaxResults)
	b.WriteString("Every call is checked against the server's security rules for the caller's identity; a permission error means the rules deny it, so do not retry it unchanged.")
	if !s.cfg.AllowWrites {
		b.WriteString(" This endpoint is read-only.")
	}
	return b.String()
}

// Handler returns the HTTP handler for the MCP endpoint.
func (s *Server) Handler() http.Handler {
	h := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return s.mcp }, &mcp.StreamableHTTPOptions{
		Stateless:    true,
		JSONResponse: true,
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.cfg.Auth != nil {
			ctx := metadata.NewIncomingContext(r.Context(), headerMetadata(r.Header))
			if _, err := s.cfg.Auth.Authenticate(ctx, Path); err != nil {
				s.refuse(w, r, status.Convert(err))
				return
			}
		}
		h.ServeHTTP(w, r)
	})
}

// refuse answers a request whose credentials failed: 403 with an
// insufficient_scope challenge when the token lacks a required scope, else
// 401. Without OAuth the challenge only names the realm.
func (s *Server) refuse(w http.ResponseWriter, r *http.Request, st *status.Status) {
	if st.Code() == codes.Unavailable {
		// The token could not be checked; the client should retry, not
		// sign in again.
		w.Header().Set("Retry-After", "30")
		http.Error(w, st.Message(), http.StatusServiceUnavailable)
		return
	}
	code := http.StatusUnauthorized
	challenge := `Bearer realm="mongorpc"`
	if s.cfg.OAuth != nil {
		errCode := ""
		switch {
		case st.Code() == codes.PermissionDenied:
			code, errCode = http.StatusForbidden, "insufficient_scope"
		case r.Header.Get("Authorization") != "":
			// RFC 6750 section 3.1: no error code when no credentials
			// were sent.
			errCode = "invalid_token"
		}
		challenge = s.cfg.OAuth.Challenge(errCode)
	}
	w.Header().Set("WWW-Authenticate", challenge)
	http.Error(w, st.Message(), code)
}

func headerMetadata(h http.Header) metadata.MD {
	md := metadata.MD{}
	for _, k := range forwardedHeaders {
		if vs := h.Values(k); len(vs) > 0 {
			md[k] = append([]string(nil), vs...)
		}
	}
	return md
}

// callContext carries the MCP request's credentials to the MongoRPC
// service as outgoing metadata.
func callContext(ctx context.Context, req *mcp.CallToolRequest) context.Context {
	var h http.Header
	if req != nil && req.Extra != nil {
		h = req.Extra.Header
	}
	return metadata.NewOutgoingContext(ctx, headerMetadata(h))
}

// toolError turns a gRPC status into an error an agent can act on.
func toolError(err error) error {
	if err == nil {
		return nil
	}
	st, ok := status.FromError(err)
	if !ok {
		return err
	}
	return fmt.Errorf("%s: %s", st.Code(), st.Message())
}

func (s *Server) database(db string) (string, error) {
	if db != "" {
		return db, nil
	}
	if s.cfg.DefaultDatabase == "" {
		return "", errors.New("database is required")
	}
	return s.cfg.DefaultDatabase, nil
}

func (s *Server) limit(n int) int {
	if n <= 0 || n > s.cfg.MaxResults {
		return s.cfg.MaxResults
	}
	return n
}

// Tool inputs and outputs.

type listCollectionsIn struct {
	Database string `json:"database,omitempty" jsonschema:"Database name. Defaults to the server's default database."`
}

type listCollectionsOut struct {
	Database    string   `json:"database"`
	Collections []string `json:"collections"`
}

type findIn struct {
	Database   string         `json:"database,omitempty" jsonschema:"Database name. Defaults to the server's default database."`
	Collection string         `json:"collection" jsonschema:"Collection name."`
	Filter     map[string]any `json:"filter,omitempty" jsonschema:"MongoDB query filter, e.g. {\"status\": \"open\", \"age\": {\"$gte\": 21}}."`
	Sort       map[string]any `json:"sort,omitempty" jsonschema:"Sort document mapping field names to 1 (ascending) or -1 (descending)."`
	Skip       int64          `json:"skip,omitempty" jsonschema:"Number of matching documents to skip."`
	Limit      int            `json:"limit,omitempty" jsonschema:"Maximum documents to return. Capped by the server."`
}

type documentsOut struct {
	Documents []map[string]any `json:"documents"`
	Truncated bool             `json:"truncated"`
}

type countIn struct {
	Database   string         `json:"database,omitempty" jsonschema:"Database name. Defaults to the server's default database."`
	Collection string         `json:"collection" jsonschema:"Collection name."`
	Filter     map[string]any `json:"filter,omitempty" jsonschema:"MongoDB query filter. Omit to count every document."`
}

type countOut struct {
	Count int64 `json:"count"`
}

type aggregateIn struct {
	Database   string           `json:"database,omitempty" jsonschema:"Database name. Defaults to the server's default database."`
	Collection string           `json:"collection" jsonschema:"Collection to run the pipeline on."`
	Pipeline   []map[string]any `json:"pipeline" jsonschema:"Aggregation stages, each an object with one stage operator. $match, $sort, $limit, $skip, $count and $sample are checked against the collection's read rule; any other stage needs admin rights."`
}

type insertIn struct {
	Database   string           `json:"database,omitempty" jsonschema:"Database name. Defaults to the server's default database."`
	Collection string           `json:"collection" jsonschema:"Collection name."`
	Documents  []map[string]any `json:"documents" jsonschema:"Documents to insert."`
}

type insertOut struct {
	InsertedIDs   []string `json:"insertedIds"`
	InsertedCount int64    `json:"insertedCount"`
}

type updateIn struct {
	Database   string         `json:"database,omitempty" jsonschema:"Database name. Defaults to the server's default database."`
	Collection string         `json:"collection" jsonschema:"Collection name."`
	Filter     map[string]any `json:"filter" jsonschema:"MongoDB query filter selecting the documents to update. Pass {} to match every document."`
	Update     map[string]any `json:"update" jsonschema:"Update operators: $set, $unset and $inc are supported."`
	Upsert     bool           `json:"upsert,omitempty" jsonschema:"Insert a document when nothing matches."`
}

type deleteIn struct {
	Database   string         `json:"database,omitempty" jsonschema:"Database name. Defaults to the server's default database."`
	Collection string         `json:"collection" jsonschema:"Collection name."`
	Filter     map[string]any `json:"filter" jsonschema:"MongoDB query filter selecting the documents to delete. Pass {} to delete every document."`
}

type writeOut struct {
	MatchedCount  int64  `json:"matchedCount"`
	ModifiedCount int64  `json:"modifiedCount"`
	DeletedCount  int64  `json:"deletedCount"`
	UpsertedID    string `json:"upsertedId,omitempty"`
}

func ptr[T any](v T) *T { return &v }

func (s *Server) addTools() {
	readOnly := &mcp.ToolAnnotations{ReadOnlyHint: true, IdempotentHint: true, OpenWorldHint: ptr(false)}

	mcp.AddTool(s.mcp, &mcp.Tool{
		Name:        "list_collections",
		Title:       "List collections",
		Description: "List the collections in a database. Needs admin rights or an \"admin\" rule.",
		Annotations: readOnly,
	}, s.listCollections)

	mcp.AddTool(s.mcp, &mcp.Tool{
		Name:        "find",
		Title:       "Find documents",
		Description: "Find documents in a collection matching a MongoDB filter, with optional sort, skip and limit.",
		Annotations: readOnly,
	}, s.find)

	mcp.AddTool(s.mcp, &mcp.Tool{
		Name:        "count",
		Title:       "Count documents",
		Description: "Count the documents in a collection that match a MongoDB filter.",
		Annotations: readOnly,
	}, s.count)

	mcp.AddTool(s.mcp, &mcp.Tool{
		Name:        "aggregate",
		Title:       "Run aggregation",
		Description: "Run a MongoDB aggregation pipeline on a collection and return the resulting documents.",
		Annotations: readOnly,
	}, s.aggregate)

	if !s.cfg.AllowWrites {
		return
	}

	mcp.AddTool(s.mcp, &mcp.Tool{
		Name:        "insert_documents",
		Title:       "Insert documents",
		Description: "Insert one or more documents into a collection.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: ptr(false), OpenWorldHint: ptr(false)},
	}, s.insert)

	mcp.AddTool(s.mcp, &mcp.Tool{
		Name:        "update_documents",
		Title:       "Update documents",
		Description: "Update every document matching a filter with $set, $unset or $inc.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: ptr(true), OpenWorldHint: ptr(false)},
	}, s.update)

	mcp.AddTool(s.mcp, &mcp.Tool{
		Name:        "delete_documents",
		Title:       "Delete documents",
		Description: "Delete every document matching a filter.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: ptr(true), IdempotentHint: true, OpenWorldHint: ptr(false)},
	}, s.delete)
}

func (s *Server) listCollections(ctx context.Context, req *mcp.CallToolRequest, in listCollectionsIn) (*mcp.CallToolResult, listCollectionsOut, error) {
	db, err := s.database(in.Database)
	if err != nil {
		return nil, listCollectionsOut{}, err
	}
	resp, err := s.client.ListCollections(callContext(ctx, req), &mongorpcv1.ListCollectionsRequest{Database: db})
	if err != nil {
		return nil, listCollectionsOut{}, toolError(err)
	}
	out := listCollectionsOut{Database: db, Collections: []string{}}
	for _, c := range resp.GetCollections() {
		out.Collections = append(out.Collections, c.GetName())
	}
	sort.Strings(out.Collections)
	return nil, out, nil
}

func (s *Server) find(ctx context.Context, req *mcp.CallToolRequest, in findIn) (*mcp.CallToolResult, documentsOut, error) {
	db, err := s.database(in.Database)
	if err != nil {
		return nil, documentsOut{}, err
	}
	filter, err := toFilter(in.Filter)
	if err != nil {
		return nil, documentsOut{}, err
	}
	sortOrder, err := toSort(in.Sort)
	if err != nil {
		return nil, documentsOut{}, err
	}
	if in.Skip < 0 {
		return nil, documentsOut{}, errors.New("skip must not be negative")
	}
	limit := s.limit(in.Limit)

	ctx, cancel := context.WithCancel(callContext(ctx, req))
	defer cancel()
	// Ask for one document more than the limit to detect truncation.
	stream, err := s.client.RunQuery(ctx, &mongorpcv1.RunQueryRequest{Query: &mongorpcv1.Query{
		Database:   db,
		Collection: in.Collection,
		Filter:     filter,
		Sort:       sortOrder,
		Skip:       in.Skip,
		Limit:      wrapperspb.Int64(int64(limit) + 1),
	}})
	if err != nil {
		return nil, documentsOut{}, toolError(err)
	}
	out, err := collect(limit, func() (*mongorpcv1.Document, error) {
		msg, recvErr := stream.Recv()
		return msg.GetDocument(), recvErr
	})
	return nil, out, toolError(err)
}

func (s *Server) count(ctx context.Context, req *mcp.CallToolRequest, in countIn) (*mcp.CallToolResult, countOut, error) {
	db, err := s.database(in.Database)
	if err != nil {
		return nil, countOut{}, err
	}
	filter, err := toFilter(in.Filter)
	if err != nil {
		return nil, countOut{}, err
	}
	resp, err := s.client.CountDocuments(callContext(ctx, req), &mongorpcv1.CountDocumentsRequest{
		Database:   db,
		Collection: in.Collection,
		Filter:     filter,
	})
	if err != nil {
		return nil, countOut{}, toolError(err)
	}
	return nil, countOut{Count: resp.GetCount()}, nil
}

func (s *Server) aggregate(ctx context.Context, req *mcp.CallToolRequest, in aggregateIn) (*mcp.CallToolResult, documentsOut, error) {
	db, err := s.database(in.Database)
	if err != nil {
		return nil, documentsOut{}, err
	}
	stages, err := toPipeline(in.Pipeline)
	if err != nil {
		return nil, documentsOut{}, err
	}

	ctx, cancel := context.WithCancel(callContext(ctx, req))
	defer cancel()
	stream, err := s.client.Aggregate(ctx, &mongorpcv1.AggregateRequest{Pipeline: &mongorpcv1.AggregationPipeline{
		Database:   db,
		Collection: in.Collection,
		Stages:     stages,
	}})
	if err != nil {
		return nil, documentsOut{}, toolError(err)
	}
	out, err := collect(s.cfg.MaxResults, func() (*mongorpcv1.Document, error) {
		msg, recvErr := stream.Recv()
		return msg.GetDocument(), recvErr
	})
	return nil, out, toolError(err)
}

// collect reads up to limit documents from recv. It reads one more to
// report whether the result was truncated.
func collect(limit int, recv func() (*mongorpcv1.Document, error)) (documentsOut, error) {
	out := documentsOut{Documents: []map[string]any{}}
	for {
		doc, err := recv()
		if errors.Is(err, io.EOF) {
			return out, nil
		}
		if err != nil {
			return documentsOut{}, err
		}
		if len(out.Documents) == limit {
			out.Truncated = true
			return out, nil
		}
		out.Documents = append(out.Documents, fromDocument(doc))
	}
}

func (s *Server) insert(ctx context.Context, req *mcp.CallToolRequest, in insertIn) (*mcp.CallToolResult, insertOut, error) {
	db, err := s.database(in.Database)
	if err != nil {
		return nil, insertOut{}, err
	}
	if len(in.Documents) == 0 {
		return nil, insertOut{}, errors.New("documents must not be empty")
	}
	docs := make([]*mongorpcv1.Document, 0, len(in.Documents))
	for i, d := range in.Documents {
		doc, docErr := toDocument(d)
		if docErr != nil {
			return nil, insertOut{}, fmt.Errorf("documents[%d]: %w", i, docErr)
		}
		docs = append(docs, doc)
	}
	resp, err := s.client.InsertMany(callContext(ctx, req), &mongorpcv1.InsertManyRequest{
		Database:   db,
		Collection: in.Collection,
		Documents:  docs,
		Ordered:    true,
	})
	if err != nil {
		return nil, insertOut{}, toolError(err)
	}
	out := insertOut{InsertedIDs: []string{}, InsertedCount: resp.GetWriteResult().GetInsertedCount()}
	for _, id := range resp.GetInsertedIds() {
		out.InsertedIDs = append(out.InsertedIDs, id.GetHex())
	}
	if out.InsertedCount == 0 {
		out.InsertedCount = int64(len(out.InsertedIDs))
	}
	return nil, out, nil
}

func (s *Server) update(ctx context.Context, req *mcp.CallToolRequest, in updateIn) (*mcp.CallToolResult, writeOut, error) {
	db, err := s.database(in.Database)
	if err != nil {
		return nil, writeOut{}, err
	}
	filter, err := toFilter(in.Filter)
	if err != nil {
		return nil, writeOut{}, err
	}
	update, err := toUpdate(in.Update)
	if err != nil {
		return nil, writeOut{}, err
	}
	resp, err := s.client.UpdateMany(callContext(ctx, req), &mongorpcv1.UpdateManyRequest{
		Database:   db,
		Collection: in.Collection,
		Filter:     filter,
		Update:     update,
		Upsert:     in.Upsert,
	})
	if err != nil {
		return nil, writeOut{}, toolError(err)
	}
	return nil, writeResult(resp.GetWriteResult()), nil
}

func (s *Server) delete(ctx context.Context, req *mcp.CallToolRequest, in deleteIn) (*mcp.CallToolResult, writeOut, error) {
	db, err := s.database(in.Database)
	if err != nil {
		return nil, writeOut{}, err
	}
	filter, err := toFilter(in.Filter)
	if err != nil {
		return nil, writeOut{}, err
	}
	resp, err := s.client.DeleteMany(callContext(ctx, req), &mongorpcv1.DeleteManyRequest{
		Database:   db,
		Collection: in.Collection,
		Filter:     filter,
	})
	if err != nil {
		return nil, writeOut{}, toolError(err)
	}
	return nil, writeResult(resp.GetWriteResult()), nil
}

func writeResult(wr *mongorpcv1.WriteResult) writeOut {
	return writeOut{
		MatchedCount:  wr.GetMatchedCount(),
		ModifiedCount: wr.GetModifiedCount(),
		DeletedCount:  wr.GetDeletedCount(),
		UpsertedID:    wr.GetUpsertedId().GetHex(),
	}
}
