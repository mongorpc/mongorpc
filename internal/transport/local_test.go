package transport_test

import (
	"context"
	"io"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	mongorpcv1 "github.com/mongorpc/mongorpc/gen/mongorpc/v1"
	"github.com/mongorpc/mongorpc/internal/transport"
)

func TestLocalChannel(t *testing.T) {
	var calls []string
	unary := []grpc.UnaryServerInterceptor{
		func(ctx context.Context, req any, info *grpc.UnaryServerInfo, h grpc.UnaryHandler) (any, error) {
			calls = append(calls, "unary:"+info.FullMethod)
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

	local := transport.NewLocalChannel()
	mongorpcv1.RegisterMongoRPCServer(transport.NewRegistrar(local, unary, stream), fakeService{})
	client := mongorpcv1.NewMongoRPCClient(local)

	// Without credentials the interceptors reject the call.
	_, err := client.ListCollections(context.Background(), &mongorpcv1.ListCollectionsRequest{Database: "app"})
	if status.Code(err) != codes.Unauthenticated {
		t.Fatalf("unary without key: %v", err)
	}

	// Outgoing metadata arrives as incoming metadata.
	ctx := metadata.AppendToOutgoingContext(context.Background(), "x-api-key", "secret")
	resp, err := client.ListCollections(ctx, &mongorpcv1.ListCollectionsRequest{Database: "app"})
	if err != nil {
		t.Fatal(err)
	}
	if got := resp.GetCollections()[0].GetName(); got != "app.users" {
		t.Errorf("got %q", got)
	}

	rs, err := client.RunQuery(ctx, &mongorpcv1.RunQueryRequest{})
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for {
		_, recvErr := rs.Recv()
		if recvErr == io.EOF {
			break
		}
		if recvErr != nil {
			t.Fatal(recvErr)
		}
		n++
	}
	if n != 3 {
		t.Errorf("received %d messages, want 3", n)
	}

	rs, err = client.RunQuery(context.Background(), &mongorpcv1.RunQueryRequest{})
	if err != nil {
		t.Fatal(err)
	}
	_, err = rs.Recv()
	if status.Code(err) != codes.Unauthenticated {
		t.Errorf("stream without key: %v", err)
	}

	// Stop reading early: cancelling the context ends the handler.
	cctx, cancel := context.WithCancel(ctx)
	rs, err = client.RunQuery(cctx, &mongorpcv1.RunQueryRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = rs.Recv(); err != nil {
		t.Fatal(err)
	}
	cancel()

	want := []string{
		"unary:/mongorpc.v1.MongoRPC/ListCollections",
		"unary:/mongorpc.v1.MongoRPC/ListCollections",
		"stream:/mongorpc.v1.MongoRPC/RunQuery",
		"stream:/mongorpc.v1.MongoRPC/RunQuery",
		"stream:/mongorpc.v1.MongoRPC/RunQuery",
	}
	if len(calls) != len(want) {
		t.Fatalf("calls = %v", calls)
	}
	for i := range want {
		if calls[i] != want[i] {
			t.Errorf("call %d = %s, want %s", i, calls[i], want[i])
		}
	}
}
