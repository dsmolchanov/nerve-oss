package localauth

import (
	"net/http/httptest"
	"neuralmail/internal/config"
	"testing"
)

func TestLocalBearerIdentity(t *testing.T) {
	cfg := config.Default()
	cfg.Security.APIKey = "admin-test"
	cfg.Security.LocalAPIKeys = []config.LocalAPIKey{{Token: "mailbox-test", InboxIDs: []string{"inbox-a"}}}
	for _, tt := range []struct {
		header         string
		ok, restricted bool
	}{
		{"", false, false}, {"Basic admin-test", false, false}, {"Bearer wrong", false, false},
		{"Bearer admin-test", true, false}, {"Bearer mailbox-test", true, true},
	} {
		req := httptest.NewRequest("POST", "/mcp", nil)
		req.Header.Set("Authorization", tt.header)
		ctx, err := Authenticate(cfg, req)
		if (err == nil) != tt.ok {
			t.Fatalf("auth ok=%v err=%v", tt.ok, err)
		}
		if err == nil {
			p, restricted := FromContext(ctx)
			if restricted != tt.restricted || (restricted && (len(p.InboxIDs) != 1 || p.InboxIDs[0] != "inbox-a")) {
				t.Fatal("wrong identity")
			}
		}
	}
	req := httptest.NewRequest("POST", "/mcp", nil)
	req.Header.Add("Authorization", "Bearer admin-test")
	req.Header.Add("Authorization", "Bearer mailbox-test")
	if _, err := Authenticate(cfg, req); err == nil {
		t.Fatal("duplicate bearer accepted")
	}
}

func TestLocalBearerIdentityActorAndRoles(t *testing.T) {
	cfg := config.Default()
	cfg.Security.LocalAPIKeys = []config.LocalAPIKey{
		{
			Token:    "agent-default",
			InboxIDs: []string{"inbox-a"},
			ActorID:  "11111111-1111-4111-8111-111111111111",
		},
		{
			Token:    "readonly-op",
			InboxIDs: []string{"inbox-a", "inbox-b"},
			ActorID:  "22222222-2222-4222-8222-222222222222",
			Role:     "operator_ro",
		},
		{
			Token:    "bad-role",
			InboxIDs: []string{"inbox-a"},
			ActorID:  "33333333-3333-4333-8333-333333333333",
			Role:     "superadmin",
		},
	}

	cases := []struct {
		token     string
		wantActor string
		wantRole  Role
		wantCount int
	}{
		{"agent-default", "11111111-1111-4111-8111-111111111111", RoleAgent, 1},
		{"readonly-op", "22222222-2222-4222-8222-222222222222", RoleOperatorRO, 2},
		{"bad-role", "33333333-3333-4333-8333-333333333333", RoleDenied, 1},
	}

	for _, tc := range cases {
		req := httptest.NewRequest("POST", "/mcp", nil)
		req.Header.Set("Authorization", "Bearer "+tc.token)
		ctx, err := Authenticate(cfg, req)
		if err != nil {
			t.Fatalf("token %s: unexpected err %v", tc.token, err)
		}
		id, ok := FromContext(ctx)
		if !ok {
			t.Fatalf("token %s: expected identity in context", tc.token)
		}
		if id.ActorID != tc.wantActor || id.Role != tc.wantRole || len(id.InboxIDs) != tc.wantCount {
			t.Fatalf("token %s: got %+v, want actor=%q role=%q inboxes=%d", tc.token, id, tc.wantActor, tc.wantRole, tc.wantCount)
		}
	}

	for _, role := range []Role{RoleOwner, RoleAgent, RoleOperatorRO, RoleOperator, RoleDenied} {
		if !role.Valid() || ParseRole(string(role)) != role {
			t.Fatalf("role %q round-trip failed", role)
		}
	}
	if ParseRole("") != "" {
		t.Fatal("empty role should return empty string for default handling")
	}
	if ParseRole("unknown") != RoleDenied {
		t.Fatal("unknown role must fail closed to RoleDenied")
	}
	if Role("custom").Valid() {
		t.Fatal("custom role unexpectedly reported valid")
	}
}
