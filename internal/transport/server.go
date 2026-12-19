package transport

import (
	"net/http"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	connectcors "connectrpc.com/cors"
	"github.com/rs/cors"
)

// Route is an extra HTTP handler served alongside the RPC procedures.
type Route struct {
	// Pattern is an http.ServeMux pattern, such as "/mcp".
	Pattern string
	Handler http.Handler
}

// NewHandler returns an http.Handler that serves every procedure registered
// on server over gRPC, gRPC-Web and Connect (protobuf or JSON), plus any
// extra routes. When corsOrigins is non-empty, browser cross-origin requests
// from those origins are allowed ("*" allows any origin).
func NewHandler(server *connect.Server, corsOrigins []string, routes ...Route) http.Handler {
	mux := http.NewServeMux()
	connecthttp.Mount(mux, server)
	for _, r := range routes {
		mux.Handle(r.Pattern, r.Handler)
	}
	if len(corsOrigins) == 0 {
		return mux
	}
	return cors.New(cors.Options{
		AllowedOrigins: corsOrigins,
		AllowedMethods: connectcors.AllowedMethods(),
		// Only headers browser clients legitimately send. Admin and identity
		// headers (x-admin-*, x-user-*, x-is-admin) are deliberately left out.
		// Mcp-Protocol-Version is sent by browser-based MCP clients.
		AllowedHeaders: append(connectcors.AllowedHeaders(), "Authorization", "X-Api-Key", "X-Client-Id", "X-Request-Id", "Mcp-Protocol-Version"),
		ExposedHeaders: append(connectcors.ExposedHeaders(), "WWW-Authenticate"),
		MaxAge:         int((2 * time.Hour).Seconds()),
	}).Handler(mux)
}

// NewHTTPServer returns an http.Server that speaks HTTP/1.1 and HTTP/2,
// including cleartext HTTP/2 (h2c) so plain gRPC clients can connect without
// TLS, while browsers and edge runtimes use HTTP/1.1.
func NewHTTPServer(addr string, handler http.Handler) *http.Server {
	var protocols http.Protocols
	protocols.SetHTTP1(true)
	protocols.SetHTTP2(true)
	protocols.SetUnencryptedHTTP2(true)
	return &http.Server{
		Addr:              addr,
		Handler:           handler,
		Protocols:         &protocols,
		ReadHeaderTimeout: 10 * time.Second,
	}
}
