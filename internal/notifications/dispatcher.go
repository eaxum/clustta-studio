package notifications

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

const (
	ChannelInApp   = "in_app"
	ChannelDiscord = "discord"
	ChannelSlack   = "slack"
	ChannelEmail   = "email"

	DefaultDiscordAPIBase = "https://discord.com/api/v10"
	DefaultSlackAPIBase   = "https://slack.com/api"
	DefaultDigestWindow   = 5 * time.Minute
	httpTimeout           = 10 * time.Second
)

type Event struct {
	Type        string `json:"type"`
	StudioID    string `json:"studio_id"`
	StudioName  string `json:"studio_name"`
	ProjectID   string `json:"project_id"`
	ProjectName string `json:"project_name"`
	AssetID     string `json:"asset_id"`
	AssetName   string `json:"asset_name"`
	ActorID     string `json:"actor_id"`
	ActorName   string `json:"actor_name"`
	Summary     string `json:"summary"`
	ActionURL   string `json:"action_url,omitempty"`
}

type ChannelConfig struct {
	Channel    string `json:"channel"`
	WebhookURL string `json:"webhook_url,omitempty"`
	BotToken   string `json:"bot_token,omitempty"`
	Enabled    bool   `json:"enabled"`
}

type RecipientChannel struct {
	UserID         string `json:"user_id"`
	Email          string `json:"email"`
	Channel        string `json:"channel"`
	ExternalHandle string `json:"external_handle"`
	Verified       bool   `json:"verified"`
	Enabled        bool   `json:"enabled"`
}

type EmailSender func(subject, body, htmlBody, recipientEmail string) error

type digestBucket struct {
	events []Event
	timer  *time.Timer
}

// Dispatcher delivers studio events to Discord, Slack, and batched Email digests.
type Dispatcher struct {
	HTTPClient     *http.Client
	DiscordAPIBase string
	SlackAPIBase   string
	SendEmail      EmailSender
	DigestWindow   time.Duration

	mu             sync.Mutex
	pendingDigests map[string]*digestBucket
}

// NewDispatcher constructs a Dispatcher with default HTTP and 5-minute email digest settings.
func NewDispatcher(sendEmail EmailSender) *Dispatcher {
	return &Dispatcher{
		HTTPClient:     &http.Client{Timeout: httpTimeout},
		DiscordAPIBase: DefaultDiscordAPIBase,
		SlackAPIBase:   DefaultSlackAPIBase,
		SendEmail:      sendEmail,
		DigestWindow:   DefaultDigestWindow,
		pendingDigests: make(map[string]*digestBucket),
	}
}

func (d *Dispatcher) httpClient() *http.Client {
	if d != nil && d.HTTPClient != nil {
		return d.HTTPClient
	}
	return &http.Client{Timeout: httpTimeout}
}

func (d *Dispatcher) discordBase() string {
	if d != nil && strings.TrimSpace(d.DiscordAPIBase) != "" {
		return strings.TrimRight(strings.TrimSpace(d.DiscordAPIBase), "/")
	}
	return DefaultDiscordAPIBase
}

func (d *Dispatcher) slackBase() string {
	if d != nil && strings.TrimSpace(d.SlackAPIBase) != "" {
		return strings.TrimRight(strings.TrimSpace(d.SlackAPIBase), "/")
	}
	return DefaultSlackAPIBase
}

// EventMaskAllows reports whether a comma-separated channel event mask includes eventType.
func EventMaskAllows(mask, eventType string) bool {
	trimmed := strings.TrimSpace(mask)
	if trimmed == "" || strings.EqualFold(trimmed, "all") {
		return true
	}
	target := strings.TrimSpace(eventType)
	if target == "" {
		return false
	}
	for _, token := range strings.Split(trimmed, ",") {
		if strings.EqualFold(strings.TrimSpace(token), target) {
			return true
		}
	}
	return false
}

// FormatEventMessage builds a concise human-readable line for webhook/DM channels.
func FormatEventMessage(ev Event) string {
	scope := strings.TrimSpace(ev.StudioName)
	if proj := strings.TrimSpace(ev.ProjectName); proj != "" {
		if scope != "" {
			scope = scope + " / " + proj
		} else {
			scope = proj
		}
	}
	actor := strings.TrimSpace(ev.ActorName)
	if actor == "" {
		actor = "Someone"
	}
	summary := strings.TrimSpace(ev.Summary)
	if summary == "" {
		summary = "updated an item"
	}
	if scope != "" {
		return fmt.Sprintf("[%s] %s %s", scope, actor, summary)
	}
	return fmt.Sprintf("%s %s", actor, summary)
}

func postJSON(client *http.Client, targetURL, authHeader string, payload interface{}, out interface{}) error {
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	req, err := http.NewRequest(http.MethodPost, targetURL, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if authHeader != "" {
		req.Header.Set("Authorization", authHeader)
	}

	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	respBytes, _ := io.ReadAll(resp.Body)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(respBytes)))
	}
	if out != nil && len(respBytes) > 0 {
		if err := json.Unmarshal(respBytes, out); err != nil {
			return err
		}
	}
	return nil
}

func getJSON(client *http.Client, targetURL, authHeader string, out interface{}) error {
	req, err := http.NewRequest(http.MethodGet, targetURL, nil)
	if err != nil {
		return err
	}
	if authHeader != "" {
		req.Header.Set("Authorization", authHeader)
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	respBytes, _ := io.ReadAll(resp.Body)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(respBytes)))
	}
	if out != nil && len(respBytes) > 0 {
		return json.Unmarshal(respBytes, out)
	}
	return nil
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// ResolveDiscordUserID resolves a Discord @username (or passes through a numeric ID) using the Studio Bot.
func (d *Dispatcher) ResolveDiscordUserID(botToken, handleOrID string) (string, error) {
	token := strings.TrimSpace(botToken)
	clean := strings.TrimSpace(handleOrID)
	clean = strings.TrimPrefix(clean, "@")
	if clean == "" {
		return "", errors.New("discord username or user id is required")
	}
	if isAllDigits(clean) {
		return clean, nil
	}
	if token == "" {
		return "", errors.New("discord bot token is required to look up a username")
	}
	if idx := strings.Index(clean, "#"); idx > 0 {
		clean = clean[:idx]
	}

	auth := "Bot " + token
	var guilds []struct {
		ID string `json:"id"`
	}
	if err := getJSON(d.httpClient(), d.discordBase()+"/users/@me/guilds", auth, &guilds); err != nil {
		return "", fmt.Errorf("discord guild lookup failed: %w", err)
	}

	var displayFallback string
	var lastSearchErr error
	for _, g := range guilds {
		var members []struct {
			Nick string `json:"nick"`
			User struct {
				ID         string `json:"id"`
				Username   string `json:"username"`
				GlobalName string `json:"global_name"`
			} `json:"user"`
		}
		searchURL := fmt.Sprintf("%s/guilds/%s/members/search?query=%s&limit=10", d.discordBase(), url.PathEscape(g.ID), url.QueryEscape(clean))
		if err := getJSON(d.httpClient(), searchURL, auth, &members); err != nil {
			lastSearchErr = err
			continue
		}
		for _, m := range members {
			if strings.EqualFold(m.User.Username, clean) && m.User.ID != "" {
				return m.User.ID, nil
			}
			if displayFallback == "" && m.User.ID != "" && (strings.EqualFold(m.User.GlobalName, clean) || strings.EqualFold(m.Nick, clean)) {
				displayFallback = m.User.ID
			}
		}
	}
	if displayFallback != "" {
		return displayFallback, nil
	}
	if lastSearchErr != nil {
		return "", fmt.Errorf("could not resolve Discord username %q (%v); ensure the bot has Server Members Intent enabled or use your numeric Discord User ID", clean, lastSearchErr)
	}
	return "", fmt.Errorf("Discord user %q was not found in any server shared with the Studio Bot", clean)
}

// SendDiscordWebhook posts a message to a Discord incoming webhook URL.
func (d *Dispatcher) SendDiscordWebhook(webhookURL, message string) error {
	target := strings.TrimSpace(webhookURL)
	if target == "" {
		return errors.New("discord webhook URL is required")
	}
	return postJSON(d.httpClient(), target, "", map[string]string{"content": message}, nil)
}

// SendDiscordDM opens or reuses a Discord DM channel with the user and sends a message via Bot token.
func (d *Dispatcher) SendDiscordDM(botToken, discordUserID, message string) error {
	token := strings.TrimSpace(botToken)
	userID := strings.TrimSpace(discordUserID)
	if token == "" || userID == "" {
		return errors.New("discord bot token and user id are required")
	}
	auth := "Bot " + token
	var dmChannel struct {
		ID string `json:"id"`
	}
	err := postJSON(
		d.httpClient(),
		d.discordBase()+"/users/@me/channels",
		auth,
		map[string]string{"recipient_id": userID},
		&dmChannel,
	)
	if err != nil {
		return err
	}
	if dmChannel.ID == "" {
		return errors.New("discord returned empty DM channel id")
	}
	return postJSON(
		d.httpClient(),
		fmt.Sprintf("%s/channels/%s/messages", d.discordBase(), dmChannel.ID),
		auth,
		map[string]string{"content": message},
		nil,
	)
}

// SendSlackWebhook posts a message to a Slack incoming webhook URL.
func (d *Dispatcher) SendSlackWebhook(webhookURL, message string) error {
	target := strings.TrimSpace(webhookURL)
	if target == "" {
		return errors.New("slack webhook URL is required")
	}
	return postJSON(d.httpClient(), target, "", map[string]string{"text": message}, nil)
}

// SendSlackDM sends a direct message or channel message using a Slack Bot token.
func (d *Dispatcher) SendSlackDM(botToken, slackTarget, message string) error {
	token := strings.TrimSpace(botToken)
	target := strings.TrimSpace(slackTarget)
	if token == "" || target == "" {
		return errors.New("slack bot token and user/channel id are required")
	}
	var resp struct {
		OK    bool   `json:"ok"`
		Error string `json:"error"`
	}
	err := postJSON(
		d.httpClient(),
		d.slackBase()+"/chat.postMessage",
		"Bearer "+token,
		map[string]string{"channel": target, "text": message},
		&resp,
	)
	if err != nil {
		return err
	}
	if !resp.OK && resp.Error != "" {
		return fmt.Errorf("slack API error: %s", resp.Error)
	}
	return nil
}

// SendVerificationCode sends a 6-digit linking code over the configured Studio Bot.
func (d *Dispatcher) SendVerificationCode(cfg ChannelConfig, externalHandle, code string) error {
	msg := fmt.Sprintf("Your Clustta notification verification code is: %s (expires in 15 minutes).", code)
	switch cfg.Channel {
	case ChannelDiscord:
		if strings.TrimSpace(cfg.BotToken) == "" {
			return errors.New("studio Discord Bot Token is required to DM verification codes")
		}
		return d.SendDiscordDM(cfg.BotToken, externalHandle, msg)
	case ChannelSlack:
		if strings.TrimSpace(cfg.BotToken) == "" {
			return errors.New("studio Slack Bot Token is required to DM verification codes")
		}
		return d.SendSlackDM(cfg.BotToken, externalHandle, msg)
	default:
		return fmt.Errorf("unsupported verification channel: %s", cfg.Channel)
	}
}

// TestChannel verifies studio notification credentials with a harmless connectivity test.
func (d *Dispatcher) TestChannel(cfg ChannelConfig) error {
	switch cfg.Channel {
	case ChannelDiscord:
		if strings.TrimSpace(cfg.WebhookURL) != "" {
			return d.SendDiscordWebhook(cfg.WebhookURL, "[Clustta] Discord studio notification test succeeded.")
		}
		if strings.TrimSpace(cfg.BotToken) != "" {
			req, err := http.NewRequest(http.MethodGet, d.discordBase()+"/users/@me", nil)
			if err != nil {
				return err
			}
			req.Header.Set("Authorization", "Bot "+strings.TrimSpace(cfg.BotToken))
			resp, err := d.httpClient().Do(req)
			if err != nil {
				return err
			}
			defer resp.Body.Close()
			if resp.StatusCode < 200 || resp.StatusCode >= 300 {
				return fmt.Errorf("discord bot auth failed with HTTP %d", resp.StatusCode)
			}
			return nil
		}
		return errors.New("discord webhook URL or bot token is required")
	case ChannelSlack:
		if strings.TrimSpace(cfg.WebhookURL) != "" {
			return d.SendSlackWebhook(cfg.WebhookURL, "[Clustta] Slack studio notification test succeeded.")
		}
		if strings.TrimSpace(cfg.BotToken) != "" {
			var authResp struct {
				OK    bool   `json:"ok"`
				Error string `json:"error"`
			}
			if err := postJSON(d.httpClient(), d.slackBase()+"/auth.test", "Bearer "+strings.TrimSpace(cfg.BotToken), map[string]string{}, &authResp); err != nil {
				return err
			}
			if !authResp.OK {
				return fmt.Errorf("slack auth.test failed: %s", authResp.Error)
			}
			return nil
		}
		return errors.New("slack webhook URL or bot token is required")
	case ChannelEmail:
		if d == nil || d.SendEmail == nil {
			return errors.New("email service is not configured")
		}
		return nil
	default:
		return fmt.Errorf("unknown notification channel: %s", cfg.Channel)
	}
}

// Deliver sends one event to an enabled & verified recipient channel.
func (d *Dispatcher) Deliver(cfg ChannelConfig, recipient RecipientChannel, ev Event) error {
	if !cfg.Enabled || !recipient.Enabled {
		return nil
	}
	msg := FormatEventMessage(ev)

	switch recipient.Channel {
	case ChannelDiscord:
		if !recipient.Verified {
			return nil
		}
		if strings.TrimSpace(cfg.BotToken) != "" && strings.TrimSpace(recipient.ExternalHandle) != "" {
			return d.SendDiscordDM(cfg.BotToken, recipient.ExternalHandle, msg)
		}
		if strings.TrimSpace(cfg.WebhookURL) != "" {
			mention := msg
			if h := strings.TrimSpace(recipient.ExternalHandle); h != "" {
				mention = fmt.Sprintf("<@%s> %s", h, msg)
			}
			return d.SendDiscordWebhook(cfg.WebhookURL, mention)
		}
		return nil

	case ChannelSlack:
		if !recipient.Verified {
			return nil
		}
		if strings.TrimSpace(cfg.BotToken) != "" && strings.TrimSpace(recipient.ExternalHandle) != "" {
			return d.SendSlackDM(cfg.BotToken, recipient.ExternalHandle, msg)
		}
		if strings.TrimSpace(cfg.WebhookURL) != "" {
			mention := msg
			if h := strings.TrimSpace(recipient.ExternalHandle); h != "" {
				mention = fmt.Sprintf("<@%s> %s", h, msg)
			}
			return d.SendSlackWebhook(cfg.WebhookURL, mention)
		}
		return nil

	case ChannelEmail:
		d.EnqueueDigest(recipient.Email, ev)
		return nil

	default:
		return nil
	}
}

// EnqueueDigest batches email notifications for the recipient across DigestWindow.
func (d *Dispatcher) EnqueueDigest(email string, ev Event) {
	addr := strings.TrimSpace(email)
	if d == nil || addr == "" || d.SendEmail == nil {
		return
	}
	window := d.DigestWindow
	if window <= 0 {
		window = DefaultDigestWindow
	}

	d.mu.Lock()
	defer d.mu.Unlock()
	bucket, ok := d.pendingDigests[addr]
	if !ok {
		bucket = &digestBucket{}
		bucket.timer = time.AfterFunc(window, func() {
			_ = d.FlushDigest(addr)
		})
		d.pendingDigests[addr] = bucket
	}
	bucket.events = append(bucket.events, ev)
}

// FlushDigest immediately delivers all buffered digest events for one email address.
func (d *Dispatcher) FlushDigest(email string) error {
	addr := strings.TrimSpace(email)
	if d == nil || addr == "" || d.SendEmail == nil {
		return nil
	}

	d.mu.Lock()
	bucket, ok := d.pendingDigests[addr]
	if !ok {
		d.mu.Unlock()
		return nil
	}
	delete(d.pendingDigests, addr)
	if bucket.timer != nil {
		bucket.timer.Stop()
	}
	events := bucket.events
	d.mu.Unlock()

	if len(events) == 0 {
		return nil
	}

	subject := "[Clustta] " + FormatEventMessage(events[0])
	if len(events) > 1 {
		subject = fmt.Sprintf("[Clustta] %d new activity updates", len(events))
	}

	var textLines []string
	var htmlLines []string
	for _, ev := range events {
		line := FormatEventMessage(ev)
		textLines = append(textLines, "- "+line)
		htmlLines = append(htmlLines, "<li>"+html.EscapeString(line)+"</li>")
	}

	body := "Here is your recent Clustta activity:\n\n" + strings.Join(textLines, "\n")
	htmlBody := "<p>Here is your recent Clustta activity:</p><ul>" + strings.Join(htmlLines, "") + "</ul>"
	return d.SendEmail(subject, body, htmlBody, addr)
}

// FlushAll delivers all pending email digest buckets immediately.
func (d *Dispatcher) FlushAll() error {
	if d == nil {
		return nil
	}
	d.mu.Lock()
	emails := make([]string, 0, len(d.pendingDigests))
	for email := range d.pendingDigests {
		emails = append(emails, email)
	}
	d.mu.Unlock()

	for _, email := range emails {
		if err := d.FlushDigest(email); err != nil {
			return err
		}
	}
	return nil
}
