package notifications

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestDeliverDiscordBotDMAndWebhook(t *testing.T) {
	var paths []string
	var payloads []map[string]string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		payloads = append(payloads, body)
		if r.URL.Path == "/users/@me/channels" {
			_ = json.NewEncoder(w).Encode(map[string]string{"id": "dm-123"})
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	d := NewDispatcher(nil)
	d.DiscordAPIBase = srv.URL

	err := d.Deliver(
		ChannelConfig{Channel: ChannelDiscord, BotToken: "bot-tok", Enabled: true},
		RecipientChannel{UserID: "u1", Channel: ChannelDiscord, ExternalHandle: "998877", Verified: true, Enabled: true},
		Event{StudioName: "Acme", ProjectName: "FilmA", ActorName: "Mia", Summary: "updated shot_010"},
	)
	if err != nil {
		t.Fatalf("Deliver bot DM failed: %v", err)
	}
	if len(paths) != 2 || paths[0] != "/users/@me/channels" || paths[1] != "/channels/dm-123/messages" {
		t.Fatalf("unexpected discord DM paths: %v", paths)
	}
	if !strings.Contains(payloads[1]["content"], "[Acme / FilmA] Mia updated shot_010") {
		t.Fatalf("unexpected DM message: %q", payloads[1]["content"])
	}

	// Unverified recipient must not be delivered
	err = d.Deliver(
		ChannelConfig{Channel: ChannelDiscord, WebhookURL: srv.URL + "/hook", Enabled: true},
		RecipientChannel{UserID: "u1", Channel: ChannelDiscord, ExternalHandle: "998877", Verified: false, Enabled: true},
		Event{Summary: "ignored"},
	)
	if err != nil || len(paths) != 2 {
		t.Fatalf("expected unverified recipient to skip delivery, paths=%v err=%v", paths, err)
	}
}

func TestEmailDigestBatchesMultipleEvents(t *testing.T) {
	var sentSubject, sentBody, sentRecipient string
	sendCount := 0

	d := NewDispatcher(func(subject, body, htmlBody, recipient string) error {
		sendCount++
		sentSubject = subject
		sentBody = body
		sentRecipient = recipient
		return nil
	})
	d.DigestWindow = time.Hour

	d.EnqueueDigest("artist@acme.com", Event{StudioName: "Acme", ProjectName: "FilmA", ActorName: "Mia", Summary: "created v1"})
	d.EnqueueDigest("artist@acme.com", Event{StudioName: "Acme", ProjectName: "FilmA", ActorName: "Leo", Summary: "changed status"})

	if sendCount != 0 {
		t.Fatalf("expected batching before flush, got %d sends", sendCount)
	}

	if err := d.FlushDigest("artist@acme.com"); err != nil {
		t.Fatalf("FlushDigest failed: %v", err)
	}
	if sendCount != 1 || sentRecipient != "artist@acme.com" {
		t.Fatalf("expected 1 digest email to artist@acme.com, got count=%d to=%s", sendCount, sentRecipient)
	}
	if !strings.Contains(sentSubject, "2 new activity updates") {
		t.Fatalf("unexpected digest subject: %s", sentSubject)
	}
	if !strings.Contains(sentBody, "created v1") || !strings.Contains(sentBody, "changed status") {
		t.Fatalf("digest body missing events: %s", sentBody)
	}
}

func TestResolveDiscordUserIDByUsername(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/users/@me/guilds":
			_ = json.NewEncoder(w).Encode([]map[string]string{{"id": "guild-1"}})
		case "/guilds/guild-1/members/search":
			_ = json.NewEncoder(w).Encode([]map[string]interface{}{
				{"nick": "Alex Studio", "user": map[string]string{"id": "555666777", "username": "alex.artist", "global_name": "Alex"}},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	d := NewDispatcher(nil)
	d.DiscordAPIBase = srv.URL

	id, err := d.ResolveDiscordUserID("bot-tok", "@alex.artist")
	if err != nil || id != "555666777" {
		t.Fatalf("expected resolved id 555666777, got %q err=%v", id, err)
	}

	numID, err := d.ResolveDiscordUserID("bot-tok", "123456789012345678")
	if err != nil || numID != "123456789012345678" {
		t.Fatalf("expected numeric id passthrough, got %q err=%v", numID, err)
	}
}

func TestEventMaskAllows(t *testing.T) {
	if !EventMaskAllows("all", "checkpoint.created") {
		t.Fatal("expected 'all' mask to allow any event")
	}
	if !EventMaskAllows("", "status.changed") {
		t.Fatal("expected empty mask to default to allow")
	}
	if !EventMaskAllows("checkpoint.created, status.changed", "status.changed") {
		t.Fatal("expected comma-separated mask to match trimmed event")
	}
	if EventMaskAllows("checkpoint.created,status.changed", "asset.updated") {
		t.Fatal("expected non-matching event to be rejected")
	}
}
