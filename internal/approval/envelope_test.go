package approval

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"testing"
	"time"
)

func sampleValidEnvelope() CanonicalEnvelopeV1 {
	return CanonicalEnvelopeV1{
		Version:         1,
		ApprovalID:      "11111111-1111-4111-8111-111111111111",
		OrgID:           "22222222-2222-4222-8222-222222222222",
		InboxID:         "33333333-3333-4333-8333-333333333333",
		RequestedBy:     "44444444-4444-4444-8444-444444444444",
		ToolName:        ToolNameSendReply,
		ThreadID:        "55555555-5555-4555-8555-555555555555",
		ParentMessageID: "66666666-6666-4666-8666-666666666666",
		Provider:        ProviderSMTP,
		RouteRevision:   strings.Repeat("a", 64),
		EnvelopeFrom:    "support@example.com",
		FromAddress:     "support@example.com",
		FromName:        "Nerve Support",
		ToAddress:       "customer@example.org",
		Subject:         "Re: Order status",
		MediaType:       MediaTypeTextPlain,
		TextBody:        "Hello there,\nYour order has shipped.\n",
		InReplyTo:       "<msg-2@example.org>",
		References:      []string{"<msg-1@example.org>", "<msg-2@example.org>"},
		PolicyID:        "support-default-v1",
		PolicyVersion:   1,
		PolicySHA256:    strings.Repeat("b", 64),
		RiskFlags:       []string{"low_confidence", "missing_disclosure"},
		CreatedAt:       "2026-12-12T10:00:00.123456Z",
		ExpiresAt:       "2026-12-13T10:00:00.123456Z",
	}
}

func TestCanonicalEnvelopeV1GoldenSerialization(t *testing.T) {
	env := sampleValidEnvelope()
	raw, digest, err := MarshalCanonical(env)
	if err != nil {
		t.Fatalf("MarshalCanonical failed: %v", err)
	}

	const wantJSON = `{"version":1,` +
		`"approval_id":"11111111-1111-4111-8111-111111111111",` +
		`"org_id":"22222222-2222-4222-8222-222222222222",` +
		`"inbox_id":"33333333-3333-4333-8333-333333333333",` +
		`"requested_by":"44444444-4444-4444-8444-444444444444",` +
		`"tool_name":"send_reply",` +
		`"thread_id":"55555555-5555-4555-8555-555555555555",` +
		`"parent_message_id":"66666666-6666-4666-8666-666666666666",` +
		`"provider":"smtp",` +
		`"route_revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",` +
		`"envelope_from":"support@example.com",` +
		`"from_address":"support@example.com",` +
		`"from_name":"Nerve Support",` +
		`"to_address":"customer@example.org",` +
		`"subject":"Re: Order status",` +
		`"media_type":"text/plain; charset=utf-8",` +
		`"text_body":"Hello there,\nYour order has shipped.\n",` +
		`"in_reply_to":"\u003cmsg-2@example.org\u003e",` +
		`"references":["\u003cmsg-1@example.org\u003e","\u003cmsg-2@example.org\u003e"],` +
		`"policy_id":"support-default-v1",` +
		`"policy_version":1,` +
		`"policy_sha256":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",` +
		`"risk_flags":["low_confidence","missing_disclosure"],` +
		`"created_at":"2026-12-12T10:00:00.123456Z",` +
		`"expires_at":"2026-12-13T10:00:00.123456Z"}`

	if string(raw) != wantJSON {
		t.Fatalf("canonical JSON mismatch:\n got: %s\nwant: %s", string(raw), wantJSON)
	}

	wantDigest := sha256.Sum256([]byte(wantJSON))
	if digest != wantDigest {
		t.Fatalf("digest mismatch: got %x want %x", digest, wantDigest)
	}

	decoded, err := UnmarshalAndVerifyCanonical(raw, digest)
	if err != nil {
		t.Fatalf("UnmarshalAndVerifyCanonical failed: %v", err)
	}
	if decoded.ApprovalID != env.ApprovalID || decoded.InReplyTo != env.InReplyTo || len(decoded.References) != 2 || len(decoded.RiskFlags) != 2 {
		t.Fatalf("decoded envelope mismatch: %+v", decoded)
	}

	// Empty optional scalars and nil slices serialize deterministically as "" and [].
	minimal := sampleValidEnvelope()
	minimal.FromName = ""
	minimal.InReplyTo = ""
	minimal.References = nil
	minimal.RiskFlags = nil
	minRaw, minDigest, err := MarshalCanonical(minimal)
	if err != nil {
		t.Fatalf("MarshalCanonical minimal failed: %v", err)
	}
	if strings.Contains(string(minRaw), "null") {
		t.Fatalf("canonical JSON emitted null: %s", string(minRaw))
	}
	if !strings.Contains(string(minRaw), `"from_name":""`) ||
		!strings.Contains(string(minRaw), `"in_reply_to":""`) ||
		!strings.Contains(string(minRaw), `"references":[]`) ||
		!strings.Contains(string(minRaw), `"risk_flags":[]`) {
		t.Fatalf("empty fields not encoded canonically: %s", string(minRaw))
	}
	minDecoded, err := UnmarshalAndVerifyCanonical(minRaw, minDigest)
	if err != nil {
		t.Fatalf("UnmarshalAndVerifyCanonical minimal failed: %v", err)
	}
	if minDecoded.References == nil || len(minDecoded.References) != 0 || minDecoded.RiskFlags == nil || len(minDecoded.RiskFlags) != 0 {
		t.Fatalf("expected non-nil empty slices, got refs=%#v flags=%#v", minDecoded.References, minDecoded.RiskFlags)
	}
}

func TestCanonicalEnvelopeTamperDetection(t *testing.T) {
	env := sampleValidEnvelope()
	raw, digest, err := MarshalCanonical(env)
	if err != nil {
		t.Fatalf("MarshalCanonical: %v", err)
	}

	t.Run("digest mismatch on single-byte tamper", func(t *testing.T) {
		tampered := append([]byte(nil), raw...)
		idx := bytes.Index(tampered, []byte("shipped"))
		if idx < 0 {
			t.Fatal("missing target substring")
		}
		tampered[idx] = 'S'
		_, err := UnmarshalAndVerifyCanonical(tampered, digest)
		if !errors.Is(err, ErrCanonicalDigestMismatch) {
			t.Fatalf("expected ErrCanonicalDigestMismatch, got %v", err)
		}
	})

	t.Run("unknown field rejected even with matching sha256", func(t *testing.T) {
		mutated := bytes.Replace(raw, []byte(`"version":1,`), []byte(`"version":1,"extra":true,`), 1)
		sum := sha256.Sum256(mutated)
		if _, err := UnmarshalAndVerifyCanonical(mutated, sum); err == nil {
			t.Fatal("expected unknown field to fail")
		}
	})

	t.Run("trailing JSON value rejected even with matching sha256", func(t *testing.T) {
		mutated := append(append([]byte(nil), raw...), []byte(`{}`)...)
		sum := sha256.Sum256(mutated)
		if _, err := UnmarshalAndVerifyCanonical(mutated, sum); err == nil {
			t.Fatal("expected trailing JSON value to fail")
		}
	})

	t.Run("whitespace non-canonical bytes rejected", func(t *testing.T) {
		mutated := bytes.Replace(raw, []byte(`"version":1,`), []byte(`"version": 1,`), 1)
		sum := sha256.Sum256(mutated)
		_, err := UnmarshalAndVerifyCanonical(mutated, sum)
		if !errors.Is(err, ErrNonCanonicalEnvelope) {
			t.Fatalf("expected ErrNonCanonicalEnvelope, got %v", err)
		}
	})

	t.Run("reordered JSON fields rejected", func(t *testing.T) {
		mutated := bytes.Replace(raw,
			[]byte(`"version":1,"approval_id":"11111111-1111-4111-8111-111111111111"`),
			[]byte(`"approval_id":"11111111-1111-4111-8111-111111111111","version":1`),
			1,
		)
		sum := sha256.Sum256(mutated)
		_, err := UnmarshalAndVerifyCanonical(mutated, sum)
		if !errors.Is(err, ErrNonCanonicalEnvelope) {
			t.Fatalf("expected ErrNonCanonicalEnvelope, got %v", err)
		}
	})

	t.Run("duplicate JSON key rejected", func(t *testing.T) {
		mutated := bytes.Replace(raw, []byte(`"version":1,`), []byte(`"version":1,"version":1,`), 1)
		sum := sha256.Sum256(mutated)
		_, err := UnmarshalAndVerifyCanonical(mutated, sum)
		if !errors.Is(err, ErrNonCanonicalEnvelope) {
			t.Fatalf("expected ErrNonCanonicalEnvelope, got %v", err)
		}
	})

	t.Run("null slice rejected", func(t *testing.T) {
		minimal := sampleValidEnvelope()
		minimal.RiskFlags = []string{}
		minRaw, _, err := MarshalCanonical(minimal)
		if err != nil {
			t.Fatal(err)
		}
		mutated := bytes.Replace(minRaw, []byte(`"risk_flags":[]`), []byte(`"risk_flags":null`), 1)
		sum := sha256.Sum256(mutated)
		_, err = UnmarshalAndVerifyCanonical(mutated, sum)
		if !errors.Is(err, ErrNonCanonicalEnvelope) {
			t.Fatalf("expected ErrNonCanonicalEnvelope for null slice, got %v", err)
		}
	})

	t.Run("empty and oversize payloads rejected", func(t *testing.T) {
		if _, err := UnmarshalAndVerifyCanonical(nil, sha256.Sum256(nil)); err == nil {
			t.Fatal("expected empty payload rejection")
		}
		oversize := bytes.Repeat([]byte("a"), MaxEnvelopeBytes+1)
		if _, err := UnmarshalAndVerifyCanonical(oversize, sha256.Sum256(oversize)); err == nil {
			t.Fatal("expected >64 KiB payload rejection")
		}
	})
}

func TestCanonicalEnvelopeNegativeMatrix(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*CanonicalEnvelopeV1)
	}{
		{"wrong version", func(e *CanonicalEnvelopeV1) { e.Version = 2 }},
		{"uppercase approval_id", func(e *CanonicalEnvelopeV1) { e.ApprovalID = "A1111111-1111-4111-8111-11111111111A" }},
		{"invalid org_id", func(e *CanonicalEnvelopeV1) { e.OrgID = "not-a-uuid" }},
		{"compact uuid inbox_id", func(e *CanonicalEnvelopeV1) { e.InboxID = strings.ReplaceAll(e.InboxID, "-", "") }},
		{"wrong tool_name", func(e *CanonicalEnvelopeV1) { e.ToolName = "compose_email" }},
		{"wrong provider", func(e *CanonicalEnvelopeV1) { e.Provider = "resend" }},
		{"short route_revision", func(e *CanonicalEnvelopeV1) { e.RouteRevision = "abcd" }},
		{"uppercase route_revision", func(e *CanonicalEnvelopeV1) { e.RouteRevision = strings.Repeat("A", 64) }},
		{"uppercase to_address", func(e *CanonicalEnvelopeV1) { e.ToAddress = "Customer@example.org" }},
		{"multi-address to_address", func(e *CanonicalEnvelopeV1) { e.ToAddress = "a@example.org, b@example.org" }},
		{"display name in to_address", func(e *CanonicalEnvelopeV1) { e.ToAddress = "Alice <alice@example.org>" }},
		{"crlf in from_name", func(e *CanonicalEnvelopeV1) { e.FromName = "Nerve\r\nBcc: evil@example.org" }},
		{"c0 ctrl in from_name", func(e *CanonicalEnvelopeV1) { e.FromName = "Nerve\x07Support" }},
		{"c1 ctrl in from_name", func(e *CanonicalEnvelopeV1) { e.FromName = "Nerve\u0085Support" }},
		{"leading space from_name", func(e *CanonicalEnvelopeV1) { e.FromName = " Nerve" }},
		{"empty subject", func(e *CanonicalEnvelopeV1) { e.Subject = "" }},
		{"crlf in subject", func(e *CanonicalEnvelopeV1) { e.Subject = "Re: Hi\r\nX-Injected: 1" }},
		{"lf in subject", func(e *CanonicalEnvelopeV1) { e.Subject = "Re: Hi\nNext" }},
		{"nul in subject", func(e *CanonicalEnvelopeV1) { e.Subject = "Re: Hi\x00Now" }},
		{"invalid utf8 subject", func(e *CanonicalEnvelopeV1) { e.Subject = string([]byte{'R', 'e', ':', ' ', 0xff}) }},
		{"over 998 octet subject", func(e *CanonicalEnvelopeV1) { e.Subject = strings.Repeat("a", 990) }},
		{"wrong media_type", func(e *CanonicalEnvelopeV1) { e.MediaType = "text/html; charset=utf-8" }},
		{"crlf in text_body", func(e *CanonicalEnvelopeV1) { e.TextBody = "line1\r\nline2" }},
		{"cr in text_body", func(e *CanonicalEnvelopeV1) { e.TextBody = "line1\rline2" }},
		{"nul in text_body", func(e *CanonicalEnvelopeV1) { e.TextBody = "hello\x00world" }},
		{"invalid utf8 text_body", func(e *CanonicalEnvelopeV1) { e.TextBody = string([]byte{0xff, 0xfe}) }},
		{"over 16 KiB text_body", func(e *CanonicalEnvelopeV1) { e.TextBody = strings.Repeat("x", MaxTextBodyBytes+1) }},
		{"invalid in_reply_to missing angles", func(e *CanonicalEnvelopeV1) { e.InReplyTo = "msg@example.org" }},
		{"nested angles in_reply_to", func(e *CanonicalEnvelopeV1) { e.InReplyTo = "<a<b@example.org>>" }},
		{"invalid reference entry", func(e *CanonicalEnvelopeV1) { e.References = []string{"<ok@example.org>", "bad"} }},
		{"over 64 KiB envelope via references", func(e *CanonicalEnvelopeV1) {
			refs := make([]string, 100)
			for i := range refs {
				refs[i] = "<" + strings.Repeat("a", 700) + "@example.org>"
			}
			e.References = refs
		}},
		{"empty policy_id", func(e *CanonicalEnvelopeV1) { e.PolicyID = "" }},
		{"non-positive policy_version", func(e *CanonicalEnvelopeV1) { e.PolicyVersion = 0 }},
		{"non-hex policy_sha256", func(e *CanonicalEnvelopeV1) { e.PolicySHA256 = strings.Repeat("z", 64) }},
		{"unsorted risk_flags", func(e *CanonicalEnvelopeV1) { e.RiskFlags = []string{"missing_disclosure", "low_confidence"} }},
		{"duplicate risk_flags", func(e *CanonicalEnvelopeV1) { e.RiskFlags = []string{"low_confidence", "low_confidence"} }},
		{"non-microsecond created_at", func(e *CanonicalEnvelopeV1) { e.CreatedAt = "2026-12-12T10:00:00Z" }},
		{"non-UTC offset created_at", func(e *CanonicalEnvelopeV1) { e.CreatedAt = "2026-12-12T10:00:00.000000+00:00" }},
		{"ttl under 1 minute", func(e *CanonicalEnvelopeV1) { e.ExpiresAt = "2026-12-12T10:00:59.123456Z" }},
		{"ttl over 168 hours", func(e *CanonicalEnvelopeV1) { e.ExpiresAt = "2026-12-19T10:00:01.123456Z" }},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := sampleValidEnvelope()
			tc.mutate(&env)
			if _, _, err := MarshalCanonical(env); err == nil {
				t.Fatalf("expected MarshalCanonical to reject %s", tc.name)
			}
		})
	}
}

func TestValidateIdempotencyKeyMatrix(t *testing.T) {
	valid := []string{
		"a",
		"req-123_456.789",
		strings.Repeat("Z", MaxIdempotencyKeyLen),
	}
	for _, key := range valid {
		sum, err := ValidateIdempotencyKey(key)
		if err != nil {
			t.Fatalf("ValidateIdempotencyKey(%q) unexpected error: %v", key, err)
		}
		if sum != sha256.Sum256([]byte(key)) {
			t.Fatalf("ValidateIdempotencyKey(%q) digest mismatch", key)
		}
	}

	invalid := []string{
		"",
		strings.Repeat("a", MaxIdempotencyKeyLen+1),
		"has space",
		"has\ttab",
		"has\nnewline",
		"has:colon",
		"has/slash",
		"unicode-é",
		"nul\x00byte",
	}
	for _, key := range invalid {
		if _, err := ValidateIdempotencyKey(key); err == nil {
			t.Fatalf("ValidateIdempotencyKey(%q) succeeded, want error", key)
		}
	}
}

func TestValidateSingleAddressAndMessageIDMatrix(t *testing.T) {
	validAddrs := map[string]string{
		"User@Example.COM":       "user@example.com",
		"a+tag_1@sub.nerve.mail": "a+tag_1@sub.nerve.mail",
		"dev@local.nerve.email":  "dev@local.nerve.email",
		"a@local.neuralmail":     "a@local.neuralmail",
	}
	for in, want := range validAddrs {
		got, err := ValidateSingleAddress(in)
		if err != nil || got != want {
			t.Fatalf("ValidateSingleAddress(%q) = (%q, %v), want (%q, nil)", in, got, err, want)
		}
	}

	invalidAddrs := []string{
		"",
		" ",
		"alice@example.com ",
		" alice@example.com",
		"Alice <alice@example.com>",
		"<alice@example.com>",
		"a@example.com, b@example.com",
		"a@example.com; b@example.com",
		`"alice@evil.com"@example.com`,
		"alice@example.com (Alice)",
		"alice..bob@example.com",
		"alice@localhost",
		"alice@example.com\r\nBcc: evil@example.com",
		"alice@example.com\x00",
		"alice@example.Kom", // Kelvin sign confusable
		strings.Repeat("a", 65) + "@example.com",
		"a@" + strings.Repeat("b.", 128) + "com",
	}
	for _, in := range invalidAddrs {
		if got, err := ValidateSingleAddress(in); err == nil {
			t.Fatalf("ValidateSingleAddress(%q) = %q, want error", in, got)
		}
	}

	validMsgIDs := []string{
		"<12345@example.com>",
		"<CABc+123=xyz.99@mail.gmail.com>",
		"<uuid_1-2@local.nerve.email>",
	}
	for _, in := range validMsgIDs {
		got, err := ValidateMessageID(in)
		if err != nil || got != in {
			t.Fatalf("ValidateMessageID(%q) = (%q, %v), want (%q, nil)", in, got, err, in)
		}
	}

	invalidMsgIDs := []string{
		"",
		"123@example.com",
		"<123@example.com",
		"123@example.com>",
		"<a@b@c>",
		"<@example.com>",
		"<abc@>",
		"<a b@example.com>",
		"<a\r\nb@example.com>",
		"<a<b>@example.com>",
		"<.a@example.com>",
		"<a..b@example.com>",
		"<a@example..com>",
		"<" + strings.Repeat("a", 980) + "@example.com>",
	}
	for _, in := range invalidMsgIDs {
		if got, err := ValidateMessageID(in); err == nil {
			t.Fatalf("ValidateMessageID(%q) = %q, want error", in, got)
		}
	}
}

func TestNormalizeHeadersSubjectAndBodyMatrix(t *testing.T) {
	subj, err := NormalizeSubject("  RE: re:  Order #42  ")
	if err != nil || subj != "Re: Order #42" {
		t.Fatalf("NormalizeSubject = (%q, %v), want (%q, nil)", subj, err, "Re: Order #42")
	}
	subj, err = NormalizeSubject("   ")
	if err != nil || subj != "Reply" {
		t.Fatalf("NormalizeSubject empty = (%q, %v), want (Reply, nil)", subj, err)
	}
	subj, err = NormalizeSubject("Re:   ")
	if err != nil || subj != "Reply" {
		t.Fatalf("NormalizeSubject bare re: = (%q, %v), want (Reply, nil)", subj, err)
	}
	if _, err := NormalizeSubject("Hi\r\nBcc: x@y.com"); err == nil {
		t.Fatal("NormalizeSubject accepted CRLF")
	}
	if _, err := NormalizeSubject("Hi\u009b31m"); err == nil {
		t.Fatal("NormalizeSubject accepted C1 control")
	}
	if _, err := NormalizeSubject(strings.Repeat("x", 990)); err == nil {
		t.Fatal("NormalizeSubject accepted >998 octet line")
	}

	body, err := NormalizeTextBody("a\r\nb\rc\n", 0)
	if err != nil || body != "a\nb\nc\n" {
		t.Fatalf("NormalizeTextBody = (%q, %v), want (%q, nil)", body, err, "a\nb\nc\n")
	}
	if _, err := NormalizeTextBody("bad\x00nul", 0); err == nil {
		t.Fatal("NormalizeTextBody accepted NUL")
	}
	if _, err := NormalizeTextBody(string([]byte{0xff}), 0); err == nil {
		t.Fatal("NormalizeTextBody accepted invalid UTF-8")
	}
	if _, err := NormalizeTextBody("12345", 4); err == nil {
		t.Fatal("NormalizeTextBody accepted body over custom limit")
	}
	if _, err := NormalizeTextBody(strings.Repeat("a", MaxTextBodyBytes+1), MaxTextBodyBytes+100); err == nil {
		t.Fatal("NormalizeTextBody exceeded 16 KiB hard cap")
	}
}

func TestRequestDigestRouteAndPolicyDigests(t *testing.T) {
	d1 := RequestDigestV1("55555555-5555-4555-8555-555555555555", "hello", true)
	d2 := RequestDigestV1("55555555-5555-4555-8555-555555555555", "hello", false)
	d3 := RequestDigestV1("55555555-5555-4555-8555-555555555555", "hello!", true)
	if d1 == d2 || d1 == d3 || d2 == d3 {
		t.Fatal("RequestDigestV1 must distinguish body and needsHumanApproval")
	}

	r1 := ComputeRouteRevision(RouteRevisionInput{
		Provider:        "SMTP",
		Host:            "Mail.Example.COM",
		Port:            587,
		Username:        "mailer",
		RequireStartTLS: true,
		HeloDomain:      "Nerve.Example.COM",
		ConfigRef:       "inbox-1",
	})
	r2 := ComputeRouteRevision(RouteRevisionInput{
		Provider:        "smtp",
		Host:            "mail.example.com",
		Port:            587,
		Username:        "mailer",
		RequireStartTLS: true,
		HeloDomain:      "nerve.example.com",
		ConfigRef:       "inbox-1",
	})
	if r1 != r2 || len(r1) != 64 {
		t.Fatalf("ComputeRouteRevision not deterministic: %q vs %q", r1, r2)
	}
	if _, err := hex.DecodeString(r1); err != nil {
		t.Fatalf("route revision not hex: %v", err)
	}

	p1 := ComputePolicySHA256(PolicyDigestInput{
		PolicyID:                "support-default-v1",
		PolicyVersion:           1,
		ApprovalMode:            "required",
		AllowOutbound:           true,
		OutboundDomainAllowlist: []string{"b.example", "A.Example", "a.example"},
		MaxTextBodyBytes:        4000,
		RulesCanonicalJSON:      []byte(`{"id":"support-default-v1"}`),
	})
	p2 := ComputePolicySHA256(PolicyDigestInput{
		PolicyID:                "support-default-v1",
		PolicyVersion:           1,
		ApprovalMode:            "REQUIRED",
		AllowOutbound:           true,
		OutboundDomainAllowlist: []string{"a.example", "b.example"},
		MaxTextBodyBytes:        4000,
		RulesCanonicalJSON:      []byte(`{"id":"support-default-v1"}`),
	})
	if p1 != p2 || len(p1) != 64 {
		t.Fatalf("ComputePolicySHA256 not canonical: %q vs %q", p1, p2)
	}

	flags, err := NormalizeRiskFlags([]string{"missing_disclosure", "low_confidence", "missing_disclosure"})
	if err != nil {
		t.Fatalf("NormalizeRiskFlags failed: %v", err)
	}
	if len(flags) != 2 || flags[0] != "low_confidence" || flags[1] != "missing_disclosure" {
		t.Fatalf("unexpected normalized flags: %#v", flags)
	}

	ts := FormatCanonicalTimestamp(time.Date(2026, 12, 12, 10, 0, 0, 123456789, time.FixedZone("EST", -5*3600)))
	if ts != "2026-12-12T15:00:00.123456Z" {
		t.Fatalf("FormatCanonicalTimestamp = %q", ts)
	}
}
