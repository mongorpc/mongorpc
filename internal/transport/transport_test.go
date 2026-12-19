package transport_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"

	"connectrpc.com/connect/v2"
	"connectrpc.com/vanguard/vanguardgrpc"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	mongorpcv1 "github.com/mongorpc/mongorpc/gen/mongorpc/v1"
	"github.com/mongorpc/mongorpc/internal/transport"
)

type fakeService struct {
	mongorpcv1.UnimplementedMongoRPCServer
}

func (fakeService) ListCollections(_ context.Context, req *mongorpcv1.ListCollectionsRequest) (*mongorpcv1.ListCollectionsResponse, error) {
	return &mongorpcv1.ListCollectionsResponse{
		Collections: []*mongorpcv1.CollectionInfo{{Name: req.GetDatabase() + ".users"}},
	}, nil
}

func (fakeService) RunQuery(_ *mongorpcv1.RunQueryRequest, stream grpc.ServerStreamingServer[mongorpcv1.RunQueryResponse]) error {
	for i := 0; i < 3; i++ {
		if err := stream.Send(&mongorpcv1.RunQueryResponse{}); err != nil {
			return err
		}
	}
	return nil
}

// requireKey mimics the auth middleware: it reads gRPC metadata and rejects
// calls without the expected API key.
func requireKey(ctx context.Context) error {
	md, _ := metadata.FromIncomingContext(ctx)
	if v := md.Get("x-api-key"); len(v) == 0 || v[0] != "secret" {
		return status.Error(codes.Unauthenticated, "missing api key")
	}
	return nil
}

func startServer(t *testing.T) (string, *[]string) {
	t.Helper()
	var calls []string
	unary := []grpc.UnaryServerInterceptor{
		func(ctx context.Context, req any, info *grpc.UnaryServerInfo, h grpc.UnaryHandler) (any, error) {
			calls = append(calls, "outer:"+info.FullMethod)
			return h(ctx, req)
		},
		func(ctx context.Context, req any, info *grpc.UnaryServerInfo, h grpc.UnaryHandler) (any, error) {
			calls = append(calls, "inner:"+info.FullMethod)
			if err := requireKey(ctx); err != nil {
				return nil, err
			}
			return h(ctx, req)
		},
	}
	stream := []grpc.StreamServerInterceptor{
		func(srv any, ss grpc.ServerStream, info *grpc.StreamServerInfo, h grpc.StreamHandler) error {
			calls = append(calls, "stream:"+info.FullMethod)
			if err := requireKey(ss.Context()); err != nil {
				return err
			}
			return h(srv, ss)
		},
	}

	server := connect.NewServer()
	reg := transport.NewRegistrar(vanguardgrpc.NewServiceRegistrar(server), unary, stream)
	mongorpcv1.RegisterMongoRPCServer(reg, fakeService{})

	if _, ok := reg.GetServiceInfo()["mongorpc.v1.MongoRPC"]; !ok {
		t.Fatal("service info not recorded")
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := transport.NewHTTPServer(ln.Addr().String(), transport.NewHandler(server, []string{"https://app.example"}))
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })
	return ln.Addr().String(), &calls
}

func TestGRPCOverH2C(t *testing.T) {
	addr, calls := startServer(t)
	conn, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	client := mongorpcv1.NewMongoRPCClient(conn)

	_, err = client.ListCollections(context.Background(), &mongorpcv1.ListCollectionsRequest{Database: "app"})
	if status.Code(err) != codes.Unauthenticated {
		t.Fatalf("expected Unauthenticated without key, got %v", err)
	}

	ctx := metadata.AppendToOutgoingContext(context.Background(), "x-api-key", "secret")
	resp, err := client.ListCollections(ctx, &mongorpcv1.ListCollectionsRequest{Database: "app"})
	if err != nil {
		t.Fatal(err)
	}
	if got := resp.GetCollections()[0].GetName(); got != "app.users" {
		t.Fatalf("got %q", got)
	}

	st, err := client.RunQuery(ctx, &mongorpcv1.RunQueryRequest{})
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for {
		if _, err := st.Recv(); err == io.EOF {
			break
		} else if err != nil {
			t.Fatal(err)
		}
		n++
	}
	if n != 3 {
		t.Fatalf("expected 3 streamed messages, got %d", n)
	}

	want := "outer:/mongorpc.v1.MongoRPC/ListCollections"
	if (*calls)[0] != want || (*calls)[1] != "inner:/mongorpc.v1.MongoRPC/ListCollections" {
		t.Fatalf("interceptor order wrong: %v", *calls)
	}
}

func TestConnectJSON(t *testing.T) {
	addr, _ := startServer(t)
	url := "http://" + addr + "/mongorpc.v1.MongoRPC/ListCollections"

	req, _ := http.NewRequest(http.MethodPost, url, strings.NewReader(`{"database":"app"}`))
	req.Header.Set("Content-Type", "application/json")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 without key, got %d", res.StatusCode)
	}

	req, _ = http.NewRequest(http.MethodPost, url, strings.NewReader(`{"database":"app"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Api-Key", "secret")
	res, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != http.StatusOK || !strings.Contains(string(body), `"app.users"`) {
		t.Fatalf("status %d body %s", res.StatusCode, body)
	}
}

func TestGRPCWeb(t *testing.T) {
	addr, _ := startServer(t)
	msg, _ := proto.Marshal(&mongorpcv1.ListCollectionsRequest{Database: "web"})
	frame := make([]byte, 5+len(msg))
	binary.BigEndian.PutUint32(frame[1:5], uint32(len(msg)))
	copy(frame[5:], msg)

	req, _ := http.NewRequest(http.MethodPost, "http://"+addr+"/mongorpc.v1.MongoRPC/ListCollections", bytes.NewReader(frame))
	req.Header.Set("Content-Type", "application/grpc-web+proto")
	req.Header.Set("X-Api-Key", "secret")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != http.StatusOK || len(body) < 5 || body[0] != 0 {
		t.Fatalf("status %d body %x", res.StatusCode, body)
	}
	size := binary.BigEndian.Uint32(body[1:5])
	var out mongorpcv1.ListCollectionsResponse
	if err := proto.Unmarshal(body[5:5+size], &out); err != nil {
		t.Fatal(err)
	}
	if out.GetCollections()[0].GetName() != "web.users" {
		t.Fatalf("got %v", &out)
	}
}

func TestCORSPreflight(t *testing.T) {
	addr, _ := startServer(t)
	req, _ := http.NewRequest(http.MethodOptions, "http://"+addr+"/mongorpc.v1.MongoRPC/ListCollections", nil)
	req.Header.Set("Origin", "https://app.example")
	req.Header.Set("Access-Control-Request-Method", "POST")
	req.Header.Set("Access-Control-Request-Headers", "connect-protocol-version,content-type,x-api-key")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if got := res.Header.Get("Access-Control-Allow-Origin"); got != "https://app.example" {
		t.Fatalf("allow-origin = %q", got)
	}

	req.Header.Set("Access-Control-Request-Headers", "content-type,x-is-admin")
	res, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.Header.Get("Access-Control-Allow-Origin") != "" {
		t.Fatal("identity headers must not be allowed cross-origin")
	}
}
