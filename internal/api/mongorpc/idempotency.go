package mongorpc

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"log/slog"
	"math"
	"sync"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/mongorpc/mongorpc/internal/auth"
)

// DefaultIdempotencyTTL is how long a write's idempotency key is remembered
// when no retention is configured.
const DefaultIdempotencyTTL = 24 * time.Hour

const (
	idempotencyDatabase   = "mongorpc_internal"
	idempotencyCollection = "idempotency_keys"
	maxIdempotencyKeyLen  = 128
)

// idempotencyState holds the retention window and whether the TTL index exists.
type idempotencyState struct {
	mu      sync.Mutex
	ttl     time.Duration
	indexed bool
}

// SetIdempotencyTTL sets how long idempotency keys are remembered. Zero or
// less restores the default.
func (s *Server) SetIdempotencyTTL(d time.Duration) {
	s.idem.mu.Lock()
	defer s.idem.mu.Unlock()
	s.idem.ttl = d
	s.idem.indexed = false
}

func (s *Server) idempotencyTTL() time.Duration {
	s.idem.mu.Lock()
	defer s.idem.mu.Unlock()
	if s.idem.ttl <= 0 {
		return DefaultIdempotencyTTL
	}
	return s.idem.ttl
}

// ttlSeconds converts the TTL to the int32 seconds a TTL index takes,
// clamped to at least one second and at most math.MaxInt32.
func ttlSeconds(ttl time.Duration) int32 {
	secs := int64(ttl / time.Second)
	switch {
	case secs < 1:
		return 1
	case secs > math.MaxInt32:
		return math.MaxInt32
	}
	return int32(secs)
}

// idempotencyRecord is what is stored per key. The response is stored
// without document contents, so the collection holds only ids, counts and
// hashes.
type idempotencyRecord struct {
	ID          string    `bson:"_id"`
	RequestHash []byte    `bson:"request_hash"`
	Response    []byte    `bson:"response"`
	CreatedAt   time.Time `bson:"created_at"`
}

// idempotentRequest is a write request that can carry an idempotency key.
type idempotentRequest interface {
	proto.Message
	GetIdempotencyKey() string
	GetTransaction() []byte
}

func (s *Server) idempotencyCollection() *mongo.Collection {
	return s.db.Client().Database(idempotencyDatabase).Collection(idempotencyCollection)
}

// ensureIdempotencyIndex creates the TTL index that expires old keys.
func (s *Server) ensureIdempotencyIndex(ctx context.Context) {
	ttl := s.idempotencyTTL()
	s.idem.mu.Lock()
	defer s.idem.mu.Unlock()
	if s.idem.indexed {
		return
	}
	_, err := s.idempotencyCollection().Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys:    bson.D{{Key: "created_at", Value: 1}},
		Options: options.Index().SetName("created_at_ttl").SetExpireAfterSeconds(ttlSeconds(ttl)),
	})
	if err != nil {
		// An index with another TTL already exists; change it in place.
		cmd := bson.D{
			{Key: "collMod", Value: idempotencyCollection},
			{Key: "index", Value: bson.D{{Key: "name", Value: "created_at_ttl"}, {Key: "expireAfterSeconds", Value: ttlSeconds(ttl)}}},
		}
		if modErr := s.db.Client().Database(idempotencyDatabase).RunCommand(ctx, cmd).Err(); modErr != nil {
			slog.Warn("Could not create the idempotency key TTL index", "error", err, "collMod", modErr)
			return
		}
	}
	s.idem.indexed = true
}

// idempotencyID scopes a key to the caller and the RPC, so two users (or two
// methods) can use the same key without seeing each other's results.
func idempotencyID(ctx context.Context, method, key string) string {
	caller := "anonymous"
	if p := auth.FromContext(ctx); p != nil {
		caller = string(p.Method) + ":" + p.UserID
		if p.Issuer != "" {
			// Subjects are only unique per issuer.
			caller = string(p.Method) + ":" + p.Issuer + "\x00" + p.UserID
		}
	}
	sum := sha256.Sum256([]byte(caller + "\x00" + method + "\x00" + key))
	return hex.EncodeToString(sum[:])
}

// requestHash fingerprints a request without its idempotency key.
func requestHash(req idempotentRequest) ([]byte, error) {
	clone := proto.Clone(req)
	m := clone.ProtoReflect()
	m.Clear(m.Descriptor().Fields().ByName("idempotency_key"))
	b, err := proto.MarshalOptions{Deterministic: true}.Marshal(clone)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(b)
	return sum[:], nil
}

// runIdempotent runs write at most once per (caller, method, key). Without a
// key it just runs write. With one, the write and the key's record commit in
// one transaction, so a retry after a lost reply returns the stored result
// (replayed is true) instead of writing again. stored strips what the record
// should not keep; the caller restores it on replay.
func runIdempotent[Resp proto.Message](
	ctx context.Context, s *Server, method string, req idempotentRequest,
	newResp func() Resp, stored func(Resp) Resp, write func(context.Context) (Resp, error),
) (resp Resp, replayed bool, err error) {
	key := req.GetIdempotencyKey()
	if key == "" {
		resp, err = write(ctx)
		return resp, false, err
	}
	if len(key) > maxIdempotencyKeyLen {
		return resp, false, status.Errorf(codes.InvalidArgument, "idempotency_key is longer than %d characters", maxIdempotencyKeyLen)
	}
	if len(req.GetTransaction()) > 0 {
		return resp, false, status.Error(codes.InvalidArgument, "idempotency_key cannot be used inside a transaction")
	}
	hash, err := requestHash(req)
	if err != nil {
		return resp, false, status.Errorf(codes.Internal, "hash request: %v", err)
	}
	id := idempotencyID(ctx, method, key)

	if resp, found, err := replayIdempotent(ctx, s, id, hash, newResp); found || err != nil {
		return resp, found, err
	}
	s.ensureIdempotencyIndex(ctx)

	sess, err := s.db.Client().StartSession()
	if err != nil {
		return resp, false, status.Errorf(codes.Internal, "start session: %v", err)
	}
	defer sess.EndSession(ctx)

	out, txErr := sess.WithTransaction(ctx, func(tctx context.Context) (any, error) {
		r, err := write(tctx)
		if err != nil {
			return nil, err
		}
		b, err := proto.Marshal(stored(r))
		if err != nil {
			return nil, status.Errorf(codes.Internal, "encode result: %v", err)
		}
		_, err = s.idempotencyCollection().InsertOne(tctx, idempotencyRecord{
			ID: id, RequestHash: hash, Response: b, CreatedAt: time.Now().UTC(),
		})
		if err != nil {
			return nil, err
		}
		return r, nil
	})
	if txErr == nil {
		r, ok := out.(Resp)
		if !ok {
			return resp, false, status.Errorf(codes.Internal, "unexpected idempotent result type %T", out)
		}
		return r, false, nil
	}

	// A request with the same key may have committed first; if so, its result wins.
	if resp, found, err := replayIdempotent(ctx, s, id, hash, newResp); found || err != nil {
		return resp, found, err
	}
	var se mongo.ServerError
	if errors.As(txErr, &se) && se.HasErrorCode(20) { // IllegalOperation: no transactions
		return resp, false, status.Error(codes.FailedPrecondition, "idempotency_key needs MongoDB transactions (a replica set or sharded cluster)")
	}
	if _, ok := status.FromError(txErr); ok {
		return resp, false, txErr
	}
	return resp, false, status.Errorf(codes.Internal, "write failed: %v", txErr)
}

// replayIdempotent returns the stored result for id, if there is one.
func replayIdempotent[Resp proto.Message](ctx context.Context, s *Server, id string, hash []byte, newResp func() Resp) (Resp, bool, error) {
	var rec idempotencyRecord
	var zero Resp
	err := s.idempotencyCollection().FindOne(ctx, bson.D{{Key: "_id", Value: id}}).Decode(&rec)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return zero, false, nil
	}
	if err != nil {
		return zero, false, status.Errorf(codes.Internal, "read idempotency key: %v", err)
	}
	if string(rec.RequestHash) != string(hash) {
		return zero, false, status.Error(codes.FailedPrecondition, "idempotency_key was already used for a different request")
	}
	resp := newResp()
	if err := proto.Unmarshal(rec.Response, resp); err != nil {
		return zero, false, status.Errorf(codes.Internal, "decode stored result: %v", err)
	}
	return resp, true, nil
}
