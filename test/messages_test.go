//go:build integration

package test

import (
	"testing"

	"github.com/zigai/gotmux/tmux"
)

func TestIntegrationMessagesAndPromptHistory(t *testing.T) {
	server, session, ctx := apiFixture(t)

	msgs, err := server.Messages(ctx, tmux.MessagesOptions{})
	if err != nil {
		t.Fatalf("server.Messages failed: %v", err)
	}

	if len(msgs) == 0 {
		t.Log("no messages returned (acceptable on fresh server)")
	}

	_, err = server.Messages(ctx, tmux.MessagesOptions{Terminal: true})
	if err != nil {
		t.Fatalf("server.Messages(Terminal) failed: %v", err)
	}

	jobs, err := server.Messages(ctx, tmux.MessagesOptions{Jobs: true})
	if err != nil {
		t.Fatalf("server.Messages(Jobs) failed: %v", err)
	}

	if len(jobs) != 0 {
		t.Fatalf("server without jobs returned %q", jobs)
	}

	client, _, _ := uiClient(t, ctx, server, session)

	clientMsgs, err := client.Messages(ctx, tmux.MessagesOptions{})
	if err != nil {
		t.Fatalf("client.Messages failed: %v", err)
	}

	for i, msg := range clientMsgs {
		if msg == "" {
			t.Fatalf("client.Messages entry %d is empty: %q", i, clientMsgs)
		}
	}

	clientJobs, err := client.Messages(ctx, tmux.MessagesOptions{Jobs: true})
	if err != nil {
		t.Fatalf("client.Messages(Jobs) failed: %v", err)
	}

	if len(clientJobs) != 0 {
		t.Fatalf("client without jobs returned %q", clientJobs)
	}

	for _, promptType := range []string{"", "command"} {
		history, err := server.PromptHistory(ctx, promptType)
		if err != nil {
			t.Fatalf("PromptHistory(%q) failed: %v", promptType, err)
		}

		if len(history) != 0 {
			t.Fatalf("empty prompt history %q returned %q", promptType, history)
		}
	}

	if err := server.ClearPromptHistory(ctx, "command"); err != nil {
		t.Fatalf("ClearPromptHistory failed: %v", err)
	}
}
