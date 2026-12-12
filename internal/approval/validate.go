package approval

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/mail"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"neuralmail/internal/emailaddr"
)

const (
	MaxIdempotencyKeyLen = 128
	MaxTextBodyBytes     = 16384 // 16 KiB
	MaxEnvelopeBytes     = 65536 // 64 KiB
	MaxHeaderBytes       = 998   // RFC 5322 line length ceiling
	MaxAddressBytes      = 254   // RFC 5321 addr-spec ceiling
	MaxLocalPartBytes    = 64    // RFC 5321 local-part ceiling
	MaxPolicyIDBytes     = 128
	MaxRiskFlagBytes     = 64
	MinApprovalTTL       = time.Minute
	MaxApprovalTTL       = 168 * time.Hour
	TimestampLayout      = "2006-01-02T15:04:05.000000Z"
)

// ValidateIdempotencyKey validates an explicit caller idempotency key
// (1..128 ASCII characters in [A-Za-z0-9._-]) and returns its SHA-256 digest.
func ValidateIdempotencyKey(key string) ([32]byte, error) {
	if len(key) < 1 || len(key) > MaxIdempotencyKeyLen {
		return [32]byte{}, fmt.Errorf("idempotency_key length must be between 1 and %d bytes", MaxIdempotencyKeyLen)
	}
	for i := 0; i < len(key); i++ {
		b := key[i]
		isAlpha := (b >= 'A' && b <= 'Z') || (b >= 'a' && b <= 'z')
		isDigit := b >= '0' && b <= '9'
		isPunct := b == '.' || b == '_' || b == '-'
		if !isAlpha && !isDigit && !isPunct {
			return [32]byte{}, fmt.Errorf("idempotency_key contains invalid character at byte %d", i)
		}
	}
	return sha256.Sum256([]byte(key)), nil
}

type requestDigestPayloadV1 struct {
	Version            int    `json:"version"`
	ThreadID           string `json:"thread_id"`
	Body               string `json:"body"`
	NeedsHumanApproval bool   `json:"needs_human_approval"`
}

// RequestDigestV1 computes the canonical input request SHA-256 digest
// independent of mutable thread state.
func RequestDigestV1(threadID, body string, needsHumanApproval bool) [32]byte {
	payload, err := json.Marshal(requestDigestPayloadV1{
		Version:            EnvelopeVersionV1,
		ThreadID:           threadID,
		Body:               body,
		NeedsHumanApproval: needsHumanApproval,
	})
	if err != nil {
		// Marshaling a fixed struct of int, string, string, bool cannot fail.
		panic(fmt.Sprintf("marshal request digest v1: %v", err))
	}
	return sha256.Sum256(payload)
}

// CanonicalUUID verifies raw is already a canonical 36-character lowercase UUID.
func CanonicalUUID(raw string) (string, error) {
	if len(raw) != 36 {
		return "", fmt.Errorf("uuid must be 36 lowercase canonical characters")
	}
	parsed, err := uuid.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("invalid uuid: %w", err)
	}
	canonical := parsed.String()
	if canonical != raw {
		return "", fmt.Errorf("uuid must be lowercase canonical form")
	}
	return canonical, nil
}

// FormatCanonicalTimestamp formats t in UTC at PostgreSQL microsecond precision.
func FormatCanonicalTimestamp(t time.Time) string {
	return t.UTC().Truncate(time.Microsecond).Format(TimestampLayout)
}

// ParseCanonicalTimestamp validates that raw is an exact UTC microsecond
// timestamp matching TimestampLayout.
func ParseCanonicalTimestamp(raw string) (time.Time, error) {
	if len(raw) != len(TimestampLayout) {
		return time.Time{}, fmt.Errorf("timestamp must match %s", TimestampLayout)
	}
	parsed, err := time.Parse(TimestampLayout, raw)
	if err != nil {
		return time.Time{}, fmt.Errorf("invalid canonical timestamp: %w", err)
	}
	if parsed.UTC().Format(TimestampLayout) != raw {
		return time.Time{}, fmt.Errorf("timestamp must be canonical UTC microsecond RFC3339")
	}
	return parsed.UTC(), nil
}

// NormalizeHeaderValue validates a header value against invalid UTF-8, NUL,
// CR/LF, C0/DEL/C1 control characters, and RFC 5322 998-octet line limits.
// Leading and trailing ASCII spaces are trimmed.
func NormalizeHeaderValue(raw string) (string, error) {
	if !utf8.ValidString(raw) {
		return "", errors.New("header value contains invalid UTF-8")
	}
	for _, r := range raw {
		if r == 0 || r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) {
			return "", fmt.Errorf("header value contains forbidden control character U+%04X", r)
		}
	}
	trimmed := strings.Trim(raw, " ")
	if len(trimmed) > MaxHeaderBytes {
		return "", fmt.Errorf("header value exceeds %d octets", MaxHeaderBytes)
	}
	return trimmed, nil
}

// NormalizeSubject normalizes a reply Subject header, deduplicating leading
// "Re:" prefixes and rejecting control characters or over-998-octet lines.
func NormalizeSubject(raw string) (string, error) {
	cleaned, err := NormalizeHeaderValue(raw)
	if err != nil {
		return "", fmt.Errorf("invalid subject: %w", err)
	}
	if cleaned == "" {
		return "Reply", nil
	}
	rest := cleaned
	for {
		if len(rest) >= 3 && strings.EqualFold(rest[:3], "re:") {
			rest = strings.TrimLeft(rest[3:], " ")
			continue
		}
		break
	}
	if rest == "" {
		return "Reply", nil
	}
	subject := "Re: " + rest
	if len("Subject: ")+len(subject) > MaxHeaderBytes {
		return "", fmt.Errorf("subject header exceeds %d octets", MaxHeaderBytes)
	}
	return subject, nil
}

// NormalizeTextBody validates plain-text body UTF-8, rejects NUL bytes,
// normalizes CRLF and bare CR to LF, and enforces the byte limit (capped at 16 KiB).
func NormalizeTextBody(raw string, maxBytes int) (string, error) {
	limit := MaxTextBodyBytes
	if maxBytes > 0 && maxBytes < limit {
		limit = maxBytes
	}
	if !utf8.ValidString(raw) {
		return "", errors.New("text body contains invalid UTF-8")
	}
	if strings.IndexByte(raw, 0) >= 0 {
		return "", errors.New("text body contains NUL byte")
	}
	normalized := strings.ReplaceAll(raw, "\r\n", "\n")
	normalized = strings.ReplaceAll(normalized, "\r", "\n")
	if len(normalized) > limit {
		return "", fmt.Errorf("text body exceeds %d bytes", limit)
	}
	return normalized, nil
}

// ValidateSingleAddress validates and canonicalizes a single bare RFC 5322
// ASCII addr-spec (no display names, angle brackets, comments, quotes,
// whitespace, control characters, or multiple addresses).
func ValidateSingleAddress(raw string) (string, error) {
	if raw == "" {
		return "", errors.New("email address is empty")
	}
	if !utf8.ValidString(raw) {
		return "", errors.New("email address contains invalid UTF-8")
	}
	if len(raw) > MaxAddressBytes {
		return "", fmt.Errorf("email address exceeds %d bytes", MaxAddressBytes)
	}
	for i := 0; i < len(raw); i++ {
		b := raw[i]
		if b < 0x20 || b >= 0x7f {
			return "", fmt.Errorf("email address contains forbidden byte 0x%02x", b)
		}
		switch b {
		case ' ', ',', ';', '<', '>', '"', '\\', '(', ')', ':', '[', ']':
			return "", fmt.Errorf("email address contains ambiguous or forbidden character %q", b)
		}
	}
	parsed, err := mail.ParseAddressList(raw)
	if err != nil {
		return "", fmt.Errorf("invalid RFC 5322 address: %w", err)
	}
	if len(parsed) != 1 || parsed[0].Name != "" || !strings.EqualFold(parsed[0].Address, raw) {
		return "", errors.New("email address must be a single bare addr-spec")
	}
	canonical, localPart, _, err := emailaddr.Canonicalize(raw)
	if err != nil {
		return "", fmt.Errorf("invalid canonical address: %w", err)
	}
	if len(localPart) > MaxLocalPartBytes {
		return "", fmt.Errorf("email local part exceeds %d bytes", MaxLocalPartBytes)
	}
	if strings.Contains(localPart, "..") {
		return "", errors.New("email local part must not contain consecutive dots")
	}
	if canonical != strings.ToLower(raw) {
		return "", errors.New("email address is not in canonical addr-spec form")
	}
	return canonical, nil
}

// ValidateMessageID validates a single RFC 5322 angle-addr Message-ID
// (<id-left@id-right>) without whitespace, control characters, comments, or
// nested angle brackets.
func ValidateMessageID(raw string) (string, error) {
	if raw == "" {
		return "", errors.New("message-id is empty")
	}
	if !utf8.ValidString(raw) {
		return "", errors.New("message-id contains invalid UTF-8")
	}
	if len("In-Reply-To: ")+len(raw) > MaxHeaderBytes {
		return "", fmt.Errorf("message-id header exceeds %d octets", MaxHeaderBytes)
	}
	for i := 0; i < len(raw); i++ {
		b := raw[i]
		if b <= 0x20 || b >= 0x7f {
			return "", fmt.Errorf("message-id contains forbidden byte 0x%02x", b)
		}
	}
	if len(raw) < 5 || raw[0] != '<' || raw[len(raw)-1] != '>' {
		return "", errors.New("message-id must be enclosed in single angle brackets")
	}
	inner := raw[1 : len(raw)-1]
	if strings.ContainsAny(inner, "<>") {
		return "", errors.New("message-id contains nested angle brackets")
	}
	parts := strings.Split(inner, "@")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", errors.New("message-id must have exact id-left@id-right form")
	}
	idLeft, idRight := parts[0], parts[1]
	if !isValidMessageIDLeft(idLeft) {
		return "", errors.New("message-id id-left contains invalid characters")
	}
	if !isValidMessageIDRight(idRight) {
		return "", errors.New("message-id id-right contains invalid characters")
	}
	return raw, nil
}

func isValidMessageIDLeft(s string) bool {
	if s == "" || s[0] == '.' || s[len(s)-1] == '.' || strings.Contains(s, "..") {
		return false
	}
	for i := 0; i < len(s); i++ {
		b := s[i]
		if !isRFC5322Atext(b) && b != '.' {
			return false
		}
	}
	return true
}

func isValidMessageIDRight(s string) bool {
	if s == "" || s[0] == '.' || s[len(s)-1] == '.' || strings.Contains(s, "..") {
		return false
	}
	for i := 0; i < len(s); i++ {
		b := s[i]
		isAlpha := (b >= 'A' && b <= 'Z') || (b >= 'a' && b <= 'z')
		isDigit := b >= '0' && b <= '9'
		if !isAlpha && !isDigit && b != '.' && b != '-' && b != '_' {
			return false
		}
	}
	return true
}

func isRFC5322Atext(b byte) bool {
	if (b >= 'A' && b <= 'Z') || (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9') {
		return true
	}
	switch b {
	case '!', '#', '$', '%', '&', '\'', '*', '+', '-', '/', '=', '?', '^', '_', '`', '{', '|', '}', '~':
		return true
	default:
		return false
	}
}

// NormalizeRiskFlags validates, sorts, and deduplicates risk flag tokens,
// returning a non-nil slice.
func NormalizeRiskFlags(flags []string) ([]string, error) {
	if len(flags) == 0 {
		return []string{}, nil
	}
	seen := make(map[string]struct{}, len(flags))
	out := make([]string, 0, len(flags))
	for _, flag := range flags {
		if err := validateRiskFlag(flag); err != nil {
			return nil, err
		}
		if _, dup := seen[flag]; dup {
			continue
		}
		seen[flag] = struct{}{}
		out = append(out, flag)
	}
	sort.Strings(out)
	return out, nil
}

func validateRiskFlag(flag string) error {
	if len(flag) < 1 || len(flag) > MaxRiskFlagBytes {
		return fmt.Errorf("risk flag length must be between 1 and %d bytes", MaxRiskFlagBytes)
	}
	for i := 0; i < len(flag); i++ {
		b := flag[i]
		isLower := b >= 'a' && b <= 'z'
		isDigit := b >= '0' && b <= '9'
		isPunct := b == '_' || b == '-' || b == '.' || b == ':'
		if !isLower && !isDigit && !isPunct {
			return fmt.Errorf("risk flag %q contains invalid byte 0x%02x", flag, b)
		}
	}
	return nil
}

func isLowerHex64(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		b := s[i]
		if !((b >= '0' && b <= '9') || (b >= 'a' && b <= 'f')) {
			return false
		}
	}
	return true
}

// RouteRevisionInput identifies the resolved outbound SMTP route without any
// passwords or secrets.
type RouteRevisionInput struct {
	Provider        string
	Host            string
	Port            int
	Username        string
	RequireStartTLS bool
	HeloDomain      string
	ConfigRef       string
}

type routeRevisionPayloadV1 struct {
	Version         int    `json:"version"`
	Provider        string `json:"provider"`
	Host            string `json:"host"`
	Port            int    `json:"port"`
	Username        string `json:"username"`
	RequireStartTLS bool   `json:"require_starttls"`
	HeloDomain      string `json:"helo_domain"`
	ConfigRef       string `json:"config_ref"`
}

// ComputeRouteRevision returns a deterministic 64-char lowercase hex SHA-256
// identifying the resolved route parameters without secrets.
func ComputeRouteRevision(in RouteRevisionInput) string {
	payload, err := json.Marshal(routeRevisionPayloadV1{
		Version:         EnvelopeVersionV1,
		Provider:        strings.ToLower(strings.TrimSpace(in.Provider)),
		Host:            strings.ToLower(strings.TrimSpace(in.Host)),
		Port:            in.Port,
		Username:        strings.TrimSpace(in.Username),
		RequireStartTLS: in.RequireStartTLS,
		HeloDomain:      strings.ToLower(strings.TrimSpace(in.HeloDomain)),
		ConfigRef:       strings.TrimSpace(in.ConfigRef),
	})
	if err != nil {
		panic(fmt.Sprintf("marshal route revision v1: %v", err))
	}
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:])
}

// PolicyDigestInput binds policy metadata, rules, approval mode, and
// delivery-affecting restrictions into a deterministic PolicySHA256.
type PolicyDigestInput struct {
	PolicyID                string
	PolicyVersion           int
	ApprovalMode            string
	AllowOutbound           bool
	OutboundDomainAllowlist []string
	MaxTextBodyBytes        int
	RulesCanonicalJSON      []byte
}

type policyDigestPayloadV1 struct {
	Version                 int      `json:"version"`
	PolicyID                string   `json:"policy_id"`
	PolicyVersion           int      `json:"policy_version"`
	ApprovalMode            string   `json:"approval_mode"`
	AllowOutbound           bool     `json:"allow_outbound"`
	OutboundDomainAllowlist []string `json:"outbound_domain_allowlist"`
	MaxTextBodyBytes        int      `json:"max_text_body_bytes"`
	RulesSHA256             string   `json:"rules_sha256"`
}

// ComputePolicySHA256 returns a deterministic 64-char lowercase hex SHA-256
// digest over the active policy and delivery restrictions.
func ComputePolicySHA256(in PolicyDigestInput) string {
	allowlist := make([]string, 0, len(in.OutboundDomainAllowlist))
	seen := make(map[string]struct{}, len(in.OutboundDomainAllowlist))
	for _, domain := range in.OutboundDomainAllowlist {
		d := strings.ToLower(strings.TrimSpace(domain))
		if d == "" {
			continue
		}
		if _, dup := seen[d]; dup {
			continue
		}
		seen[d] = struct{}{}
		allowlist = append(allowlist, d)
	}
	sort.Strings(allowlist)

	rulesSum := sha256.Sum256(in.RulesCanonicalJSON)
	payload, err := json.Marshal(policyDigestPayloadV1{
		Version:                 EnvelopeVersionV1,
		PolicyID:                strings.TrimSpace(in.PolicyID),
		PolicyVersion:           in.PolicyVersion,
		ApprovalMode:            strings.ToLower(strings.TrimSpace(in.ApprovalMode)),
		AllowOutbound:           in.AllowOutbound,
		OutboundDomainAllowlist: allowlist,
		MaxTextBodyBytes:        in.MaxTextBodyBytes,
		RulesSHA256:             hex.EncodeToString(rulesSum[:]),
	})
	if err != nil {
		panic(fmt.Sprintf("marshal policy digest v1: %v", err))
	}
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:])
}
