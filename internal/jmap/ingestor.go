package jmap

import (
	"context"
	"errors"
	"time"

	"neuralmail/internal/store"
)

type Email struct {
	ID          string
	ThreadID    string
	Subject     string
	Text        string
	HTML        string
	From        store.Participant
	To          []store.Participant
	CC          []store.Participant
	ReceivedAt  time.Time
	InternetMsg string
	InReplyTo   string
	References  []string
}

type Client interface {
	FetchChanges(ctx context.Context, sinceState string) ([]Email, string, error)
	Name() string
}

type NoopClient struct{}

func (n NoopClient) FetchChanges(_ context.Context, _ string) ([]Email, string, error) {
	return nil, "", nil
}

func (n NoopClient) Name() string { return "noop" }

var ErrNotConfigured = errors.New("jmap client not configured")

func Ingest(ctx context.Context, client Client, st *store.Store, inboxID string, sinceState string) (string, []string, error) {
	emails, newState, err := client.FetchChanges(ctx, sinceState)
	if err != nil {
		return sinceState, nil, err
	}
	var ids []string
	for _, email := range emails {
		msg := messageFromEmail(email)
		_, msgID, err := st.InsertMessageWithThread(ctx, inboxID, email.ThreadID, msg)
		if err != nil {
			return sinceState, ids, err
		}
		ids = append(ids, msgID)
	}
	return newState, ids, nil
}

func messageFromEmail(email Email) store.Message {
	return store.Message{
		Direction:         "inbound",
		Subject:           email.Subject,
		Text:              email.Text,
		HTML:              email.HTML,
		CreatedAt:         email.ReceivedAt,
		ProviderMessageID: email.ID,
		ProviderThreadID:  email.ThreadID,
		InternetMessageID: email.InternetMsg,
		InReplyTo:         email.InReplyTo,
		References:        email.References,
		From:              email.From,
		To:                email.To,
		CC:                email.CC,
	}
}
