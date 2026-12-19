// Package transport serves the MongoRPC gRPC service implementation over
// gRPC, gRPC-Web and the Connect protocol (binary or JSON) from a single
// HTTP listener.
//
// The service is still implemented against the protoc-gen-go-grpc stubs.
// connectrpc.com/vanguard/vanguardgrpc adapts those stubs onto a
// connect-go server, and connecthttp negotiates the wire protocol per
// request by content type. Existing grpc-go interceptors (auth, rules,
// rate limiting, logging) keep working because the Registrar in this
// package threads them into every registered method.
package transport

import (
	"context"
	"sync"

	"google.golang.org/grpc"
)

// Registrar is a grpc.ServiceRegistrar that wraps every registered method
// with a chain of grpc-go interceptors before forwarding the registration
// to another registrar. It also records service info so that gRPC server
// reflection can list the registered services.
type Registrar struct {
	next   grpc.ServiceRegistrar
	unary  grpc.UnaryServerInterceptor
	stream grpc.StreamServerInterceptor

	mu       sync.Mutex
	services map[string]grpc.ServiceInfo
}

// NewRegistrar returns a Registrar that applies the given interceptors, in
// order, to every service registered through it and then registers the
// service with next.
func NewRegistrar(next grpc.ServiceRegistrar, unary []grpc.UnaryServerInterceptor, stream []grpc.StreamServerInterceptor) *Registrar {
	return &Registrar{
		next:     next,
		unary:    chainUnary(unary),
		stream:   chainStream(stream),
		services: make(map[string]grpc.ServiceInfo),
	}
}

// RegisterService implements grpc.ServiceRegistrar.
func (r *Registrar) RegisterService(desc *grpc.ServiceDesc, impl any) {
	wrapped := *desc
	wrapped.Methods = make([]grpc.MethodDesc, len(desc.Methods))
	wrapped.Streams = make([]grpc.StreamDesc, len(desc.Streams))

	info := grpc.ServiceInfo{Metadata: desc.Metadata}

	for i, m := range desc.Methods {
		handler := m.Handler
		unary := r.unary
		wrapped.Methods[i] = grpc.MethodDesc{
			MethodName: m.MethodName,
			Handler: func(srv any, ctx context.Context, dec func(any) error, _ grpc.UnaryServerInterceptor) (any, error) {
				return handler(srv, ctx, dec, unary)
			},
		}
		info.Methods = append(info.Methods, grpc.MethodInfo{Name: m.MethodName})
	}

	for i, s := range desc.Streams {
		handler := s.Handler
		stream := r.stream
		streamInfo := &grpc.StreamServerInfo{
			FullMethod:     "/" + desc.ServiceName + "/" + s.StreamName,
			IsClientStream: s.ClientStreams,
			IsServerStream: s.ServerStreams,
		}
		wrapped.Streams[i] = grpc.StreamDesc{
			StreamName:    s.StreamName,
			ClientStreams: s.ClientStreams,
			ServerStreams: s.ServerStreams,
			Handler: func(srv any, ss grpc.ServerStream) error {
				if stream == nil {
					return handler(srv, ss)
				}
				return stream(srv, ss, streamInfo, handler)
			},
		}
		info.Methods = append(info.Methods, grpc.MethodInfo{
			Name:           s.StreamName,
			IsClientStream: s.ClientStreams,
			IsServerStream: s.ServerStreams,
		})
	}

	r.mu.Lock()
	r.services[desc.ServiceName] = info
	r.mu.Unlock()

	r.next.RegisterService(&wrapped, impl)
}

// GetServiceInfo returns the services registered so far, keyed by fully
// qualified service name. It satisfies reflection.ServiceInfoProvider.
func (r *Registrar) GetServiceInfo() map[string]grpc.ServiceInfo {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make(map[string]grpc.ServiceInfo, len(r.services))
	for k, v := range r.services {
		out[k] = v
	}
	return out
}

// chainUnary composes interceptors so that the first one is outermost,
// matching grpc.ChainUnaryInterceptor. It returns nil for an empty chain,
// which tells generated handlers to call the implementation directly.
func chainUnary(interceptors []grpc.UnaryServerInterceptor) grpc.UnaryServerInterceptor {
	switch len(interceptors) {
	case 0:
		return nil
	case 1:
		return interceptors[0]
	}
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		return interceptors[0](ctx, req, info, unaryStep(interceptors, 1, info, handler))
	}
}

func unaryStep(interceptors []grpc.UnaryServerInterceptor, i int, info *grpc.UnaryServerInfo, final grpc.UnaryHandler) grpc.UnaryHandler {
	if i == len(interceptors) {
		return final
	}
	return func(ctx context.Context, req any) (any, error) {
		return interceptors[i](ctx, req, info, unaryStep(interceptors, i+1, info, final))
	}
}

// chainStream composes stream interceptors with the first one outermost,
// matching grpc.ChainStreamInterceptor.
func chainStream(interceptors []grpc.StreamServerInterceptor) grpc.StreamServerInterceptor {
	switch len(interceptors) {
	case 0:
		return nil
	case 1:
		return interceptors[0]
	}
	return func(srv any, ss grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
		return interceptors[0](srv, ss, info, streamStep(interceptors, 1, info, handler))
	}
}

func streamStep(interceptors []grpc.StreamServerInterceptor, i int, info *grpc.StreamServerInfo, final grpc.StreamHandler) grpc.StreamHandler {
	if i == len(interceptors) {
		return final
	}
	return func(srv any, ss grpc.ServerStream) error {
		return interceptors[i](srv, ss, info, streamStep(interceptors, i+1, info, final))
	}
}
