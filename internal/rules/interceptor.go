// Package rules provides middleware for rules enforcement.
package rules

import (
	"context"
	"fmt"
	"log/slog"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	mongorpcv1 "github.com/mongorpc/mongorpc/gen/mongorpc/v1"
	"github.com/mongorpc/mongorpc/internal/auth"
)

// RulesInterceptor creates a gRPC interceptor that enforces security rules.
//
// Every MongoRPC method must be mapped by PlanChecks; unmapped methods are
// denied. Identity comes only from the verified principal placed in the
// context by the authentication interceptor, never from client metadata.
func RulesInterceptor(engine *Engine) grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req interface{}, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (interface{}, error) {
		if err := authorize(ctx, engine, info.FullMethod, req); err != nil {
			return nil, err
		}
		return handler(ctx, req)
	}
}

// StreamRulesInterceptor creates a streaming interceptor for rules
// enforcement. Each message received from the client is checked before the
// handler sees it.
func StreamRulesInterceptor(engine *Engine) grpc.StreamServerInterceptor {
	return func(srv interface{}, ss grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
		if isPassthrough(info.FullMethod) {
			return handler(srv, ss)
		}
		return handler(srv, &rulesStream{ServerStream: ss, engine: engine, method: info.FullMethod})
	}
}

// rulesStream checks every inbound message against the rules.
type rulesStream struct {
	grpc.ServerStream
	engine *Engine
	method string
}

func (s *rulesStream) RecvMsg(m interface{}) error {
	if err := s.ServerStream.RecvMsg(m); err != nil {
		return err
	}
	return authorize(s.Context(), s.engine, s.method, m)
}

// authorize evaluates every check an RPC needs and returns a gRPC error
// when any of them fails.
func authorize(ctx context.Context, engine *Engine, fullMethod string, req interface{}) error {
	if isPassthrough(fullMethod) {
		return nil
	}

	checks, ok := PlanChecks(fullMethod, req)
	if !ok {
		slog.Warn("Access denied: method has no rules mapping", "method", fullMethod)
		return status.Error(codes.PermissionDenied, "access denied")
	}

	principal := auth.FromContext(ctx)
	if principal != nil && principal.IsAdmin {
		// Verified admins bypass rules, like a server-side admin SDK.
		return nil
	}

	for _, c := range checks {
		rulesReq := &Request{
			Database:     c.Database,
			Collection:   c.Collection,
			DocumentID:   c.DocumentID,
			Operation:    c.Operation,
			IncomingData: c.Incoming,
		}
		ApplyPrincipal(rulesReq, principal)

		if c.PerDocument && engine.NeedsDocument(rulesReq) {
			// The rule reads `existing`: the handler evaluates it against
			// each document it returns.
			continue
		}

		allowed, err := engine.Evaluate(ctx, rulesReq)
		if err != nil {
			if engine.NeedsDocument(rulesReq) {
				// For example CountDocuments or Aggregate against a rule on
				// `existing`: there is no single document to decide it on.
				slog.Warn("Access denied: rule needs a document", "method", fullMethod, "operation", c.Operation, "collection", c.Collection, "error", err)
				return status.Error(codes.PermissionDenied, "access denied: this collection's rule reads `existing`, which this RPC cannot check per document")
			}
			slog.Error("Rules evaluation error", "method", fullMethod, "error", err)
			return status.Error(codes.Internal, "rules evaluation failed")
		}
		if !allowed {
			slog.Warn("Access denied by rules",
				"method", fullMethod,
				"operation", c.Operation,
				"database", c.Database,
				"collection", c.Collection,
				"user", rulesReq.UserID,
			)
			return status.Error(codes.PermissionDenied, "access denied")
		}
	}
	return nil
}

// ApplyPrincipal copies a verified principal's identity onto a rules
// request. A nil principal leaves the request anonymous.
func ApplyPrincipal(req *Request, p *auth.Principal) {
	if p == nil {
		return
	}
	req.UserID = p.UserID
	req.UserEmail = p.Email
	req.IsAdmin = p.IsAdmin
	req.Method = string(p.Method)
	req.Scopes = p.Scopes
	req.Claims = p.Claims
}

// UpdateIncoming is what an update rule sees as `incoming`: the update
// operators, keyed by name (for example incoming['$set']).
func UpdateIncoming(spec *mongorpcv1.UpdateSpec) map[string]interface{} {
	return updateSpecToMap(spec)
}

func updateSpecToMap(spec *mongorpcv1.UpdateSpec) map[string]interface{} {
	if spec == nil {
		return nil
	}
	result := make(map[string]interface{})

	// Handle Operators
	if ops := spec.GetOperators(); ops != nil {
		// helper to convert map value
		convertMap := func(m map[string]*mongorpcv1.Value) map[string]interface{} {
			res := make(map[string]interface{})
			for k, v := range m {
				res[k], _ = valueToInterface(v)
			}
			return res
		}

		if ops.Set != nil {
			result["$set"] = convertMap(ops.Set)
		}
		if ops.Unset != nil {
			result["$unset"] = ops.Unset
		}
		if ops.Inc != nil {
			result["$inc"] = convertMap(ops.Inc)
		}
		if ops.Mul != nil {
			result["$mul"] = convertMap(ops.Mul)
		}
		if ops.Min != nil {
			result["$min"] = convertMap(ops.Min)
		}
		if ops.Max != nil {
			result["$max"] = convertMap(ops.Max)
		}
		if ops.Rename != nil {
			res := make(map[string]interface{})
			for k, v := range ops.Rename {
				res[k] = v
			}
			result["$rename"] = res
		}
	}

	return result
}

func documentToMap(doc *mongorpcv1.Document) map[string]interface{} {
	if doc == nil || doc.Fields == nil {
		return nil
	}
	result := make(map[string]interface{})
	for k, v := range doc.Fields {
		result[k], _ = valueToInterface(v)
	}
	return result
}

func valueToInterface(val *mongorpcv1.Value) (interface{}, error) {
	if val == nil {
		return nil, nil
	}

	switch v := val.ValueType.(type) {
	case *mongorpcv1.Value_NullValue:
		return nil, nil
	case *mongorpcv1.Value_BooleanValue:
		return v.BooleanValue, nil
	case *mongorpcv1.Value_Int32Value:
		return v.Int32Value, nil
	case *mongorpcv1.Value_Int64Value:
		return v.Int64Value, nil
	case *mongorpcv1.Value_DoubleValue:
		return v.DoubleValue, nil
	case *mongorpcv1.Value_StringValue:
		return v.StringValue, nil
	case *mongorpcv1.Value_BytesValue:
		return v.BytesValue, nil
	case *mongorpcv1.Value_ObjectIdValue:
		if v.ObjectIdValue == nil {
			return nil, nil
		}
		return v.ObjectIdValue.Hex, nil
	case *mongorpcv1.Value_MapValue:
		if v.MapValue == nil {
			return nil, nil
		}
		result := make(map[string]interface{})
		for k, fieldVal := range v.MapValue.Fields {
			val, err := valueToInterface(fieldVal)
			if err != nil {
				return nil, err
			}
			result[k] = val
		}
		return result, nil
	case *mongorpcv1.Value_ArrayValue:
		if v.ArrayValue == nil {
			return nil, nil
		}
		result := make([]interface{}, 0, len(v.ArrayValue.Values))
		for _, itemVal := range v.ArrayValue.Values {
			val, err := valueToInterface(itemVal)
			if err != nil {
				return nil, err
			}
			result = append(result, val)
		}
		return result, nil
	case *mongorpcv1.Value_TimestampValue:
		if v.TimestampValue == nil {
			return nil, nil
		}
		return v.TimestampValue.AsTime(), nil
	case *mongorpcv1.Value_Decimal128Value:
		return v.Decimal128Value.GetValue(), nil
	case *mongorpcv1.Value_UuidValue:
		return v.UuidValue.GetValue(), nil
	case *mongorpcv1.Value_RegexValue:
		return v.RegexValue.GetPattern(), nil
	case *mongorpcv1.Value_GeoPointValue:
		return map[string]interface{}{"type": "Point", "coordinates": []interface{}{v.GeoPointValue.GetLongitude(), v.GeoPointValue.GetLatitude()}}, nil
	case *mongorpcv1.Value_MinKeyValue, *mongorpcv1.Value_MaxKeyValue:
		return nil, nil
	default:
		return nil, fmt.Errorf("unsupported value type: %T", val.ValueType)
	}
}
