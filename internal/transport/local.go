package transport

import (
	"context"
	"fmt"
	"io"
	"sync"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// LocalChannel is an in-process gRPC channel. Services registered on it
// can be called through generated gRPC clients without a network hop.
//
// Register it behind a Registrar so calls run through the same
// interceptor chain (authentication, rules, rate limiting, logging) as
// calls arriving over the network. Outgoing metadata on the caller's
// context becomes incoming metadata on the server side, so credentials
// are verified exactly as they would be for a remote client.
//
// Unary and server-streaming methods are supported; client-streaming and
// bidirectional methods return Unimplemented.
type LocalChannel struct {
	mu      sync.RWMutex
	methods map[string]localMethod
	streams map[string]localStream
}

type localMethod struct {
	impl    any
	handler grpc.MethodHandler
}

type localStream struct {
	impl any
	desc grpc.StreamDesc
}

// NewLocalChannel returns an empty LocalChannel.
func NewLocalChannel() *LocalChannel {
	return &LocalChannel{
		methods: make(map[string]localMethod),
		streams: make(map[string]localStream),
	}
}

var (
	_ grpc.ServiceRegistrar    = (*LocalChannel)(nil)
	_ grpc.ClientConnInterface = (*LocalChannel)(nil)
)

// RegisterService implements grpc.ServiceRegistrar.
func (c *LocalChannel) RegisterService(desc *grpc.ServiceDesc, impl any) {
	c.mu.Lock()
	defer c.mu.Unlock()
	prefix := "/" + desc.ServiceName + "/"
	for _, m := range desc.Methods {
		c.methods[prefix+m.MethodName] = localMethod{impl: impl, handler: m.Handler}
	}
	for _, s := range desc.Streams {
		c.streams[prefix+s.StreamName] = localStream{impl: impl, desc: s}
	}
}

// Invoke implements grpc.ClientConnInterface for unary methods.
func (c *LocalChannel) Invoke(ctx context.Context, method string, args, reply any, _ ...grpc.CallOption) error {
	c.mu.RLock()
	m, ok := c.methods[method]
	c.mu.RUnlock()
	if !ok {
		return status.Errorf(codes.Unimplemented, "unknown method %s", method)
	}
	in, ok := args.(proto.Message)
	if !ok {
		return status.Errorf(codes.Internal, "request is not a proto message: %T", args)
	}
	out, ok := reply.(proto.Message)
	if !ok {
		return status.Errorf(codes.Internal, "reply is not a proto message: %T", reply)
	}

	dec := func(dst any) error {
		msg, ok := dst.(proto.Message)
		if !ok {
			return fmt.Errorf("cannot decode into %T", dst)
		}
		proto.Merge(msg, in)
		return nil
	}
	resp, err := m.handler(m.impl, serverContext(ctx), dec, nil)
	if err != nil {
		return toStatus(err)
	}
	if msg, ok := resp.(proto.Message); ok && msg != nil {
		proto.Reset(out)
		proto.Merge(out, msg)
	}
	return nil
}

// NewStream implements grpc.ClientConnInterface for server-streaming
// methods.
func (c *LocalChannel) NewStream(ctx context.Context, desc *grpc.StreamDesc, method string, _ ...grpc.CallOption) (grpc.ClientStream, error) {
	c.mu.RLock()
	s, ok := c.streams[method]
	c.mu.RUnlock()
	if !ok {
		return nil, status.Errorf(codes.Unimplemented, "unknown method %s", method)
	}
	if s.desc.ClientStreams || desc.ClientStreams {
		return nil, status.Errorf(codes.Unimplemented, "client streaming is not supported in-process: %s", method)
	}

	ctx, cancel := context.WithCancel(ctx)
	cs := &localClientStream{
		ctx:    ctx,
		cancel: cancel,
		msgs:   make(chan proto.Message),
		done:   make(chan error, 1),
	}
	cs.server = &localServerStream{ctx: serverContext(ctx), client: cs}
	cs.run = func() {
		err := s.desc.Handler(s.impl, cs.server)
		cs.done <- err
	}
	return cs, nil
}

// serverContext turns the caller's outgoing metadata into incoming
// metadata, as a network hop would.
func serverContext(ctx context.Context) context.Context {
	md, _ := metadata.FromOutgoingContext(ctx)
	ctx = metadata.NewOutgoingContext(ctx, nil)
	return metadata.NewIncomingContext(ctx, md.Copy())
}

func toStatus(err error) error {
	if _, ok := status.FromError(err); ok {
		return err
	}
	return status.Error(codes.Unknown, err.Error())
}

// localClientStream is the caller's side of an in-process server stream.
type localClientStream struct {
	ctx    context.Context
	cancel context.CancelFunc
	server *localServerStream
	run    func()

	once   sync.Once
	req    proto.Message
	msgs   chan proto.Message
	done   chan error
	closed bool
	err    error
}

func (s *localClientStream) Header() (metadata.MD, error) { return nil, nil }
func (s *localClientStream) Trailer() metadata.MD         { return nil }
func (s *localClientStream) Context() context.Context     { return s.ctx }

func (s *localClientStream) SendMsg(m any) error {
	if s.req != nil {
		return status.Error(codes.Internal, "server-streaming call accepts one request")
	}
	msg, ok := m.(proto.Message)
	if !ok {
		return status.Errorf(codes.Internal, "request is not a proto message: %T", m)
	}
	s.req = proto.Clone(msg)
	return nil
}

func (s *localClientStream) CloseSend() error {
	s.start()
	return nil
}

func (s *localClientStream) start() {
	s.once.Do(func() { go s.run() })
}

func (s *localClientStream) RecvMsg(m any) error {
	if s.closed {
		return s.err
	}
	s.start()
	out, ok := m.(proto.Message)
	if !ok {
		return status.Errorf(codes.Internal, "reply is not a proto message: %T", m)
	}
	select {
	case msg := <-s.msgs:
		proto.Reset(out)
		proto.Merge(out, msg)
		return nil
	case err := <-s.done:
		s.closed = true
		s.cancel()
		if err != nil {
			s.err = toStatus(err)
		} else {
			s.err = io.EOF
		}
		return s.err
	case <-s.ctx.Done():
		s.closed = true
		s.err = status.FromContextError(s.ctx.Err()).Err()
		return s.err
	}
}

// localServerStream is the handler's side of an in-process server stream.
type localServerStream struct {
	ctx    context.Context
	client *localClientStream
	recv   bool
}

func (s *localServerStream) SetHeader(metadata.MD) error  { return nil }
func (s *localServerStream) SendHeader(metadata.MD) error { return nil }
func (s *localServerStream) SetTrailer(metadata.MD)       {}
func (s *localServerStream) Context() context.Context     { return s.ctx }

func (s *localServerStream) SendMsg(m any) error {
	msg, ok := m.(proto.Message)
	if !ok {
		return status.Errorf(codes.Internal, "response is not a proto message: %T", m)
	}
	select {
	case s.client.msgs <- proto.Clone(msg):
		return nil
	case <-s.ctx.Done():
		return status.FromContextError(s.ctx.Err()).Err()
	}
}

func (s *localServerStream) RecvMsg(m any) error {
	if s.recv || s.client.req == nil {
		return io.EOF
	}
	msg, ok := m.(proto.Message)
	if !ok {
		return fmt.Errorf("cannot decode into %T", m)
	}
	s.recv = true
	proto.Merge(msg, s.client.req)
	return nil
}

// Tee returns a grpc.ServiceRegistrar that registers every service with
// each of the given registrars.
func Tee(registrars ...grpc.ServiceRegistrar) grpc.ServiceRegistrar {
	return tee(registrars)
}

type tee []grpc.ServiceRegistrar

func (t tee) RegisterService(desc *grpc.ServiceDesc, impl any) {
	for _, r := range t {
		r.RegisterService(desc, impl)
	}
}
