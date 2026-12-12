// Package localauth holds OSS-only bearer identities. These are independent
// of cloud organizations and never grant cloud/delegation scopes.
package localauth

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"net/http"
	"neuralmail/internal/config"
	"strings"
)

var ErrForbidden = errors.New("local inbox access denied")

// Role classifies an OSS local principal for capability and approval checks.
type Role string

const (
	RoleOwner      Role = "owner"
	RoleAgent      Role = "agent"
	RoleOperatorRO Role = "operator_ro"
	RoleOperator   Role = "operator"
	RoleDenied     Role = "denied"
)

// ParseRole maps a configured role string to a typed Role. An empty string
// returns "" so callers can apply a context-specific default; any unrecognized
// non-empty value fails closed as RoleDenied.
func ParseRole(raw string) Role {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "":
		return ""
	case string(RoleOwner):
		return RoleOwner
	case string(RoleAgent):
		return RoleAgent
	case string(RoleOperatorRO):
		return RoleOperatorRO
	case string(RoleOperator):
		return RoleOperator
	case string(RoleDenied):
		return RoleDenied
	default:
		return RoleDenied
	}
}

// Valid reports whether r is one of the defined OSS localauth roles.
func (r Role) Valid() bool {
	switch r {
	case RoleOwner, RoleAgent, RoleOperatorRO, RoleOperator, RoleDenied:
		return true
	default:
		return false
	}
}

type Identity struct {
	ActorID      string
	Role         Role
	InboxIDs     []string
	OrgID        string
	CanReconcile bool
}
type identityKey struct{}

func FromContext(ctx context.Context) (Identity, bool) {
	p, ok := ctx.Value(identityKey{}).(Identity)
	return p, ok
}
func WithIdentity(ctx context.Context, p Identity) context.Context {
	return context.WithValue(ctx, identityKey{}, p)
}

func Authenticate(cfg config.Config, r *http.Request) (context.Context, error) {
	if cfg.Security.APIKey == "" && len(cfg.Security.LocalAPIKeys) == 0 {
		return r.Context(), nil
	}
	values := r.Header.Values("Authorization")
	if len(values) != 1 {
		return nil, ErrForbidden
	}
	parts := strings.Fields(values[0])
	if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") {
		return nil, ErrForbidden
	}
	digest := sha256.Sum256([]byte(parts[1]))
	matches := func(key string) bool {
		expected := sha256.Sum256([]byte(key))
		return subtle.ConstantTimeCompare(digest[:], expected[:]) == 1
	}
	if cfg.Security.APIKey != "" && matches(cfg.Security.APIKey) {
		return r.Context(), nil
	}
	for _, key := range cfg.Security.LocalAPIKeys {
		if matches(key.Token) {
			role := ParseRole(key.Role)
			if role == "" {
				role = RoleAgent
			}
			return WithIdentity(r.Context(), Identity{
				ActorID:  strings.TrimSpace(key.ActorID),
				Role:     role,
				InboxIDs: append([]string(nil), key.InboxIDs...),
			}), nil
		}
	}
	return nil, ErrForbidden
}
