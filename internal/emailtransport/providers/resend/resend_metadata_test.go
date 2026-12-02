package resend

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/iotest"

	"neuralmail/internal/emailtransport"
)

func TestResendMetadataResponsesAreBounded(t *testing.T) {
	calls := map[string]func(Config) (string, error){
		"send receipt": func(cfg Config) (string, error) {
			msg := emailtransport.OutboundMessage{
				From: "sender@example.com", To: []string{"to@example.com"}, Subject: "Example", TextBody: "Example",
			}
			return NewOutboundAdapter(cfg).SendMessage(context.Background(), msg, "example")
		},
		"attachment descriptor": func(cfg Config) (string, error) {
			attachment, err := NewReceivingClient(cfg).GetAttachment(context.Background(), "received", "example")
			if err != nil {
				return "", err
			}
			return attachment.ID, nil
		},
	}
	const object = `{"id":"example"}`
	for name, call := range calls {
		t.Run(name, func(t *testing.T) {
			for _, tc := range []struct {
				name        string
				bytes       int
				interrupted bool
			}{
				{"ordinary JSON", len(object), false}, {"exact limit", maxResendMetadataBytes, false},
				{"past limit", maxResendMetadataBytes + 2, false}, {"incomplete transfer", len(object), true},
			} {
				t.Run(tc.name, func(t *testing.T) {
					input := strings.NewReader(object + strings.Repeat(" ", tc.bytes-len(object)))
					var body io.Reader = input
					if tc.interrupted {
						body = io.MultiReader(input, iotest.ErrReader(io.ErrUnexpectedEOF))
					}
					attempts := 0
					client := &http.Client{Transport: outboundRoundTripFunc(func(*http.Request) (*http.Response, error) {
						attempts++
						return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(body)}, nil
					})}
					id, err := call(Config{APIKey: "test", HTTPClient: client})
					switch {
					case tc.bytes > maxResendMetadataBytes:
						if !errors.Is(err, errResendMetadataTooLarge) || id != "" || input.Len() != 1 {
							t.Fatalf("id=%q err=%v unread=%d", id, err, input.Len())
						}
					case tc.interrupted:
						if err == nil || id != "" {
							t.Fatalf("interrupted metadata produced id=%q err=%v", id, err)
						}
					default:
						if err != nil || id != "example" {
							t.Fatalf("id=%q err=%v", id, err)
						}
					}
					if attempts != 1 {
						t.Fatalf("got %d provider attempts, want one", attempts)
					}
				})
			}
		})
	}
}

func TestResendAttachmentErrorsUseOnlyStatus(t *testing.T) {
	for _, status := range []int{http.StatusNotFound, http.StatusBadGateway} {
		const detail = "example provider detail"
		body := strings.NewReader(detail + strings.Repeat(" ", maxReceivingErrorResponseBytes))
		client := &http.Client{Transport: outboundRoundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: status, Body: io.NopCloser(body)}, nil
		})}
		result, err := NewReceivingClient(Config{HTTPClient: client}).GetAttachment(context.Background(), "received", "example")
		if err == nil || result != nil || strings.Contains(err.Error(), detail) || body.Len() != len(detail) {
			t.Fatalf("status=%d result=%v err=%v unread=%d", status, result, err, body.Len())
		}
		if errors.Is(err, ErrAttachmentNotFound) != (status == http.StatusNotFound) {
			t.Fatalf("unexpected retention classification for status=%d err=%v", status, err)
		}
	}
}
