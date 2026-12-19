package rules

import (
	"context"
	"testing"
)

func TestEngine_DefaultDeny(t *testing.T) {
	engine, err := NewEngine()
	if err != nil {
		t.Fatalf("failed to create engine: %v", err)
	}

	req := &Request{
		Database:   "test",
		Collection: "users",
		Operation:  OpRead,
	}

	allowed, err := engine.Evaluate(context.Background(), req)
	if err != nil {
		t.Fatalf("evaluation error: %v", err)
	}

	if allowed {
		t.Error("expected default deny, got allow")
	}
}

func TestEngine_DefaultAllow(t *testing.T) {
	engine, err := NewEngine()
	if err != nil {
		t.Fatalf("failed to create engine: %v", err)
	}

	engine.SetDefaultAllow(OpRead, true)

	req := &Request{
		Database:   "test",
		Collection: "users",
		Operation:  OpRead,
	}

	allowed, err := engine.Evaluate(context.Background(), req)
	if err != nil {
		t.Fatalf("evaluation error: %v", err)
	}

	if !allowed {
		t.Error("expected allow after SetDefaultAllow(true)")
	}
}

func TestEngine_AddRule(t *testing.T) {
	engine, err := NewEngine()
	if err != nil {
		t.Fatalf("failed to create engine: %v", err)
	}

	// Add a rule that always allows
	err = engine.AddRule("test/users", "read", "true")
	if err != nil {
		t.Fatalf("failed to add rule: %v", err)
	}

	req := &Request{
		Database:   "test",
		Collection: "users",
		Operation:  OpRead,
	}

	allowed, err := engine.Evaluate(context.Background(), req)
	if err != nil {
		t.Fatalf("evaluation error: %v", err)
	}

	if !allowed {
		t.Error("expected allow with 'true' rule")
	}
}

func TestEngine_AddRule_InvalidExpression(t *testing.T) {
	engine, err := NewEngine()
	if err != nil {
		t.Fatalf("failed to create engine: %v", err)
	}

	// Add an invalid rule
	err = engine.AddRule("test/users", "read", "invalid syntax !!!")
	if err == nil {
		t.Error("expected error for invalid expression")
	}
}

func TestEngine_AuthBasedRule(t *testing.T) {
	engine, err := NewEngine()
	if err != nil {
		t.Fatalf("failed to create engine: %v", err)
	}

	// Add a rule that checks admin status
	err = engine.AddRule("test/admin", "read", "auth.isAdmin == true")
	if err != nil {
		t.Fatalf("failed to add rule: %v", err)
	}

	// Test with non-admin
	req := &Request{
		Database:   "test",
		Collection: "admin",
		Operation:  OpRead,
		IsAdmin:    false,
	}

	allowed, err := engine.Evaluate(context.Background(), req)
	if err != nil {
		t.Fatalf("evaluation error: %v", err)
	}

	if allowed {
		t.Error("expected deny for non-admin")
	}

	// Test with admin
	req.IsAdmin = true
	allowed, err = engine.Evaluate(context.Background(), req)
	if err != nil {
		t.Fatalf("evaluation error: %v", err)
	}

	if !allowed {
		t.Error("expected allow for admin")
	}
}

func TestEngine_LoadConfig(t *testing.T) {
	engine, err := NewEngine()
	if err != nil {
		t.Fatalf("failed to create engine: %v", err)
	}

	config := &Config{
		Rules: []RuleConfig{
			{Path: "test/public", Operation: "read", Allow: "true"},
			{Path: "test/private", Operation: "read", Allow: "auth.isAdmin"},
		},
	}

	err = engine.LoadConfig(config)
	if err != nil {
		t.Fatalf("failed to load config: %v", err)
	}

	// Test public rule
	req := &Request{
		Database:   "test",
		Collection: "public",
		Operation:  OpRead,
	}

	allowed, err := engine.Evaluate(context.Background(), req)
	if err != nil {
		t.Fatalf("evaluation error: %v", err)
	}

	if !allowed {
		t.Error("expected allow for public collection")
	}
}

func TestNeedsDocument(t *testing.T) {
	e, err := NewEngine()
	if err != nil {
		t.Fatal(err)
	}
	must := func(path, op, expr string) {
		if err := e.AddRule(path, op, expr); err != nil {
			t.Fatal(err)
		}
	}
	must("d/owned", "read", "existing.owner == auth.userId")
	must("d/open", "read", `auth.userId != "" && request.collection == "existing"`)
	must("*/*", "read", "has(existing.public) && existing.public")

	cases := map[string]bool{"owned": true, "open": false, "other": true}
	for coll, want := range cases {
		if got := e.NeedsDocument(&Request{Database: "d", Collection: coll, Operation: OpRead}); got != want {
			t.Errorf("%s: got %v, want %v", coll, got, want)
		}
	}
	if e.NeedsDocument(&Request{Database: "d", Collection: "owned", Operation: OpCreate}) {
		t.Error("no create rule: should not need a document")
	}
}
