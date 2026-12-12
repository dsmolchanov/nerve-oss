package approval

import (
	"bytes"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode/utf8"
)

const (
	EnvelopeVersionV1  = 1
	ToolNameSendReply  = "send_reply"
	ProviderSMTP       = "smtp"
	MediaTypeTextPlain = "text/plain; charset=utf-8"
)

var (
	// ErrCanonicalDigestMismatch indicates the stored or supplied canonical bytes
	// do not match the expected SHA-256 digest.
	ErrCanonicalDigestMismatch = errors.New("canonical envelope sha256 mismatch")
	// ErrNonCanonicalEnvelope indicates the bytes decode into an envelope whose
	// canonical re-encoding differs from the input bytes.
	ErrNonCanonicalEnvelope = errors.New("envelope bytes are not in canonical form")
)

// CanonicalEnvelopeV1 is the exact 25-field canonical approval snapshot.
// Field order is locked by golden tests; do not reorder, add omitempty,
// introduce maps, or use pointer scalars.
type CanonicalEnvelopeV1 struct {
	Version         int      `json:"version"`
	ApprovalID      string   `json:"approval_id"`
	OrgID           string   `json:"org_id"`
	InboxID         string   `json:"inbox_id"`
	RequestedBy     string   `json:"requested_by"`
	ToolName        string   `json:"tool_name"`
	ThreadID        string   `json:"thread_id"`
	ParentMessageID string   `json:"parent_message_id"`
	Provider        string   `json:"provider"`
	RouteRevision   string   `json:"route_revision"`
	EnvelopeFrom    string   `json:"envelope_from"`
	FromAddress     string   `json:"from_address"`
	FromName        string   `json:"from_name"`
	ToAddress       string   `json:"to_address"`
	Subject         string   `json:"subject"`
	MediaType       string   `json:"media_type"`
	TextBody        string   `json:"text_body"`
	InReplyTo       string   `json:"in_reply_to"`
	References      []string `json:"references"`
	PolicyID        string   `json:"policy_id"`
	PolicyVersion   int      `json:"policy_version"`
	PolicySHA256    string   `json:"policy_sha256"`
	RiskFlags       []string `json:"risk_flags"`
	CreatedAt       string   `json:"created_at"`
	ExpiresAt       string   `json:"expires_at"`
}

// MarshalCanonical validates all 25 fields of env, encodes it canonically with
// json.Marshal (never emitting null for slices), enforces the 64 KiB envelope
// bound, and returns the canonical bytes and their SHA-256 digest.
func MarshalCanonical(env CanonicalEnvelopeV1) ([]byte, [32]byte, error) {
	if env.References == nil {
		env.References = []string{}
	}
	if env.RiskFlags == nil {
		env.RiskFlags = []string{}
	}
	if err := validateCanonicalEnvelopeV1(env); err != nil {
		return nil, [32]byte{}, err
	}
	raw, err := json.Marshal(env)
	if err != nil {
		return nil, [32]byte{}, fmt.Errorf("marshal canonical envelope: %w", err)
	}
	if len(raw) == 0 || len(raw) > MaxEnvelopeBytes {
		return nil, [32]byte{}, fmt.Errorf("canonical envelope size %d exceeds maximum %d bytes", len(raw), MaxEnvelopeBytes)
	}
	sum := sha256.Sum256(raw)
	return raw, sum, nil
}

// UnmarshalAndVerifyCanonical verifies raw against expectedSHA256, strictly
// decodes a single JSON object with DisallowUnknownFields, re-encodes it
// canonically, and asserts byte-for-byte equality with raw.
func UnmarshalAndVerifyCanonical(raw []byte, expectedSHA256 [32]byte) (CanonicalEnvelopeV1, error) {
	if len(raw) == 0 || len(raw) > MaxEnvelopeBytes {
		return CanonicalEnvelopeV1{}, fmt.Errorf("canonical envelope size %d out of range [1,%d]", len(raw), MaxEnvelopeBytes)
	}
	actual := sha256.Sum256(raw)
	if subtle.ConstantTimeCompare(actual[:], expectedSHA256[:]) != 1 {
		return CanonicalEnvelopeV1{}, ErrCanonicalDigestMismatch
	}

	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()

	var env CanonicalEnvelopeV1
	if err := dec.Decode(&env); err != nil {
		return CanonicalEnvelopeV1{}, fmt.Errorf("decode canonical envelope: %w", err)
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return CanonicalEnvelopeV1{}, errors.New("canonical envelope contains trailing JSON value")
	}

	reencoded, _, err := MarshalCanonical(env)
	if err != nil {
		return CanonicalEnvelopeV1{}, fmt.Errorf("validate decoded canonical envelope: %w", err)
	}
	if !bytes.Equal(raw, reencoded) {
		return CanonicalEnvelopeV1{}, ErrNonCanonicalEnvelope
	}
	if env.References == nil {
		env.References = []string{}
	}
	if env.RiskFlags == nil {
		env.RiskFlags = []string{}
	}
	return env, nil
}

func validateCanonicalEnvelopeV1(env CanonicalEnvelopeV1) error {
	if env.Version != EnvelopeVersionV1 {
		return fmt.Errorf("unsupported envelope version %d", env.Version)
	}
	for _, pair := range []struct {
		name  string
		value string
	}{
		{"approval_id", env.ApprovalID},
		{"org_id", env.OrgID},
		{"inbox_id", env.InboxID},
		{"requested_by", env.RequestedBy},
		{"thread_id", env.ThreadID},
		{"parent_message_id", env.ParentMessageID},
	} {
		if _, err := CanonicalUUID(pair.value); err != nil {
			return fmt.Errorf("invalid %s: %w", pair.name, err)
		}
	}
	if env.ToolName != ToolNameSendReply {
		return fmt.Errorf("unsupported tool_name %q", env.ToolName)
	}
	if env.Provider != ProviderSMTP {
		return fmt.Errorf("unsupported provider %q", env.Provider)
	}
	if !isLowerHex64(env.RouteRevision) {
		return errors.New("route_revision must be 64 lowercase hex characters")
	}
	for _, pair := range []struct {
		name  string
		value string
	}{
		{"envelope_from", env.EnvelopeFrom},
		{"from_address", env.FromAddress},
		{"to_address", env.ToAddress},
	} {
		canon, err := ValidateSingleAddress(pair.value)
		if err != nil {
			return fmt.Errorf("invalid %s: %w", pair.name, err)
		}
		if canon != pair.value {
			return fmt.Errorf("%s must be lowercase canonical addr-spec", pair.name)
		}
	}
	if env.FromName != "" {
		cleaned, err := NormalizeHeaderValue(env.FromName)
		if err != nil {
			return fmt.Errorf("invalid from_name: %w", err)
		}
		if cleaned != env.FromName {
			return errors.New("from_name must not have leading or trailing spaces")
		}
		if len("From: ")+len(env.FromName)+len(" <")+len(env.FromAddress)+len(">") > MaxHeaderBytes {
			return fmt.Errorf("From header exceeds %d octets", MaxHeaderBytes)
		}
	}
	if env.Subject == "" {
		return errors.New("subject is required")
	}
	cleanedSubject, err := NormalizeHeaderValue(env.Subject)
	if err != nil {
		return fmt.Errorf("invalid subject: %w", err)
	}
	if cleanedSubject != env.Subject {
		return errors.New("subject must not have leading or trailing spaces")
	}
	if len("Subject: ")+len(env.Subject) > MaxHeaderBytes {
		return fmt.Errorf("subject header exceeds %d octets", MaxHeaderBytes)
	}
	if env.MediaType != MediaTypeTextPlain {
		return fmt.Errorf("unsupported media_type %q", env.MediaType)
	}
	if !utf8.ValidString(env.TextBody) {
		return errors.New("text_body contains invalid UTF-8")
	}
	if strings.IndexByte(env.TextBody, 0) >= 0 {
		return errors.New("text_body contains NUL byte")
	}
	if strings.IndexByte(env.TextBody, '\r') >= 0 {
		return errors.New("text_body must use LF-only line endings")
	}
	if len(env.TextBody) > MaxTextBodyBytes {
		return fmt.Errorf("text_body exceeds %d bytes", MaxTextBodyBytes)
	}
	if env.InReplyTo != "" {
		validID, err := ValidateMessageID(env.InReplyTo)
		if err != nil || validID != env.InReplyTo {
			return fmt.Errorf("invalid in_reply_to: %w", err)
		}
	}
	for i, ref := range env.References {
		validID, err := ValidateMessageID(ref)
		if err != nil || validID != ref {
			return fmt.Errorf("invalid references[%d]: %w", i, err)
		}
	}
	if env.PolicyID == "" || len(env.PolicyID) > MaxPolicyIDBytes {
		return fmt.Errorf("policy_id length must be between 1 and %d bytes", MaxPolicyIDBytes)
	}
	cleanedPolicyID, err := NormalizeHeaderValue(env.PolicyID)
	if err != nil || cleanedPolicyID != env.PolicyID || strings.ContainsAny(env.PolicyID, " \t\r\n") {
		return errors.New("invalid policy_id")
	}
	if env.PolicyVersion <= 0 {
		return errors.New("policy_version must be positive")
	}
	if !isLowerHex64(env.PolicySHA256) {
		return errors.New("policy_sha256 must be 64 lowercase hex characters")
	}
	for i, flag := range env.RiskFlags {
		if err := validateRiskFlag(flag); err != nil {
			return fmt.Errorf("invalid risk_flags[%d]: %w", i, err)
		}
		if i > 0 && env.RiskFlags[i-1] >= flag {
			return errors.New("risk_flags must be strictly sorted and deduplicated")
		}
	}
	createdAt, err := ParseCanonicalTimestamp(env.CreatedAt)
	if err != nil {
		return fmt.Errorf("invalid created_at: %w", err)
	}
	expiresAt, err := ParseCanonicalTimestamp(env.ExpiresAt)
	if err != nil {
		return fmt.Errorf("invalid expires_at: %w", err)
	}
	ttl := expiresAt.Sub(createdAt)
	if ttl < MinApprovalTTL || ttl > MaxApprovalTTL {
		return fmt.Errorf("approval ttl %s outside allowed range [%s,%s]", ttl, MinApprovalTTL, MaxApprovalTTL)
	}
	return nil
}
