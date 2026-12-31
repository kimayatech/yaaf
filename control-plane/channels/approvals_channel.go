package channels

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// approvalPost is a message in a workspace's approvals channel.
type approvalPost struct {
	ws, channel, ts, what string
	// outcome is set when the answer came before Slack had taken the message.
	outcome string
}

// ApprovalNotice describes a tool call that waits for a person.
type ApprovalNotice struct {
	RunID, CallID, ToolName string
	AgentName               string
	Args                    map[string]any
	InboxURL                string // where to answer it in Studio; may be empty
}

var slackChannelID = regexp.MustCompile(`^[CG][A-Z0-9]{2,20}$`)

// SetApprovalsChannel names the Slack channel that hears about tool calls waiting for a
// person, by its id. An empty id turns the messages off.
func (g *Gateway) SetApprovalsChannel(ws, channelID string) error {
	channelID = strings.TrimSpace(channelID)
	if channelID != "" && !slackChannelID.MatchString(channelID) {
		return errApprovalsChannelID
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.slack[ws] == nil {
		return ErrNotConfigured
	}
	c := *g.slack[ws]
	c.ApprovalsChannel = channelID
	g.slack[ws] = &c
	return nil
}

var errApprovalsChannelID = errors.New("approvals channel: give the channel's id, such as C0123ABCD; Slack shows it at the end of the channel's details")

// CheckApprovalsChannel posts a short message to a channel with the workspace's Slack app,
// to find out before the channel is saved whether the app can post there.
func (g *Gateway) CheckApprovalsChannel(ws, channelID string) error {
	channelID = strings.TrimSpace(channelID)
	if !slackChannelID.MatchString(channelID) {
		return errApprovalsChannelID
	}
	g.mu.RLock()
	c := g.slack[ws]
	g.mu.RUnlock()
	if c == nil {
		return ErrNotConfigured
	}
	_, err := g.postSlackMessageErr(*c, channelID, "", "Tool calls that wait for a person's approval will be posted in this channel.", nil)
	var refused *SlackError
	if errors.As(err, &refused) {
		switch refused.Code {
		case "not_in_channel":
			return fmt.Errorf("approvals channel: the Slack app isn't in that channel. Invite it there, then save again (%w)", err)
		case "channel_not_found":
			return fmt.Errorf("approvals channel: Slack doesn't know that channel, or the app can't see it. Check the id, and invite the app if the channel is private (%w)", err)
		}
		return fmt.Errorf("approvals channel: the Slack app couldn't post there (%w)", err)
	}
	return err
}

// approvalOutcome is how a request ended, kept for a while after it was answered.
type approvalOutcome struct {
	text string
	at   time.Time
}

const approvalOutcomeKept = time.Hour

func (g *Gateway) rememberApprovalOutcome(key, text string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	now := time.Now()
	if len(g.approvalOutcomes) >= 2000 {
		for k, o := range g.approvalOutcomes {
			if now.Sub(o.at) > approvalOutcomeKept {
				delete(g.approvalOutcomes, k)
			}
		}
		if len(g.approvalOutcomes) >= 2000 {
			clear(g.approvalOutcomes)
		}
	}
	g.approvalOutcomes[key] = approvalOutcome{text: text, at: now}
}

// approvalOutcome is the text that says how a request ended, or "" if this instance
// doesn't know.
func (g *Gateway) approvalOutcome(runID, callID string) string {
	g.mu.RLock()
	defer g.mu.RUnlock()
	o, ok := g.approvalOutcomes[runID+"|"+callID]
	if !ok || time.Since(o.at) > approvalOutcomeKept {
		return ""
	}
	return o.text
}

// followRun notes that a Slack or Teams conversation follows a run until stop is called.
func (g *Gateway) followRun(runID string) (stop func()) {
	g.mu.Lock()
	g.followed[runID]++
	g.mu.Unlock()
	return func() {
		g.mu.Lock()
		if g.followed[runID]--; g.followed[runID] <= 0 {
			delete(g.followed, runID)
		}
		g.mu.Unlock()
	}
}

// Following says whether a Slack or Teams conversation on this instance follows the run
// now, and so asks for its approvals there. A conversation stops following a long run
// after a while.
func (g *Gateway) Following(runID string) bool {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.followed[runID] > 0
}

// FollowRunForTest marks a run as followed, as a conversation's relay does.
func (g *Gateway) FollowRunForTest(runID string) (stop func()) { return g.followRun(runID) }

func (g *Gateway) tracksApprovalPost(runID, callID string) bool {
	g.mu.RLock()
	defer g.mu.RUnlock()
	_, ok := g.approvalPosts[runID+"|"+callID]
	return ok
}

// slackMessageWithButtons reads a message as it is now. open says that it still has its
// approval buttons, and text is what its first section says. It needs the app's permission
// to read the channel's history; without it open is false.
func (g *Gateway) slackMessageWithButtons(cfg SlackConfig, channel, ts string) (text string, open bool) {
	if ts == "" {
		return "", false
	}
	q := url.Values{"channel": {channel}, "latest": {ts}, "oldest": {ts}, "inclusive": {"true"}, "limit": {"1"}}
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, cfg.APIBaseURL+"/conversations.history?"+q.Encode(), nil)
	if err != nil {
		return "", false
	}
	req.Header.Set("Authorization", "Bearer "+cfg.BotToken)
	resp, err := g.clientFor(cfg.workspace).Do(req)
	if err != nil {
		return "", false
	}
	defer resp.Body.Close()
	var out struct {
		OK       bool `json:"ok"`
		Messages []struct {
			TS     string `json:"ts"`
			Blocks []struct {
				Type string `json:"type"`
				Text struct {
					Text string `json:"text"`
				} `json:"text"`
				Elements []struct {
					ActionID string `json:"action_id"`
				} `json:"elements"`
			} `json:"blocks"`
		} `json:"messages"`
	}
	if json.NewDecoder(io.LimitReader(resp.Body, maxChannelBody)).Decode(&out) != nil || !out.OK || len(out.Messages) != 1 || out.Messages[0].TS != ts {
		return "", false
	}
	for _, b := range out.Messages[0].Blocks {
		switch b.Type {
		case "section":
			if text == "" {
				text = b.Text.Text
			}
		case "actions":
			for _, e := range b.Elements {
				if e.ActionID == "yaaf_approve" || e.ActionID == "yaaf_reject" {
					open = true
				}
			}
		}
	}
	return text, open && text != ""
}

// postSlackEphemeral tells one person in a channel something, without changing a message.
func (g *Gateway) postSlackEphemeral(cfg SlackConfig, channel, user, text string) {
	b, _ := json.Marshal(map[string]any{"channel": channel, "user": user, "text": text})
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, cfg.APIBaseURL+"/chat.postEphemeral", bytes.NewReader(b))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+cfg.BotToken)
	if resp, err := g.clientFor(cfg.workspace).Do(req); err == nil {
		resp.Body.Close()
	}
}

// slackText makes s safe to show in a Slack message.
func slackText(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace(s)
}

// slackCode shows s as code in a Slack message.
func slackCode(s string) string {
	return "`" + slackText(strings.ReplaceAll(s, "`", "'")) + "`"
}

// AnnounceApproval posts a tool call that waits for a person to the workspace's approvals
// channel, with buttons to answer it. Without such a channel it does nothing. It returns
// when Slack has answered.
func (g *Gateway) AnnounceApproval(ws string, n ApprovalNotice) {
	g.mu.RLock()
	c := g.slack[ws]
	g.mu.RUnlock()
	if c == nil || c.ApprovalsChannel == "" {
		return
	}
	cfg := *c
	what := slackCode(n.ToolName)
	if n.AgentName != "" {
		what += " for agent " + slackCode(n.AgentName)
	}
	text := "*Approval needed:* " + what
	if len(n.Args) > 0 {
		var args bytes.Buffer
		enc := json.NewEncoder(&args)
		enc.SetEscapeHTML(false) // slackText does that, the way Slack wants it
		_ = enc.Encode(n.Args)
		text += "\n```" + slackText(strings.ReplaceAll(shortenTo(strings.TrimSpace(args.String()), 600), "`", "'")) + "```"
	}
	if n.InboxURL != "" {
		text += "\n<" + n.InboxURL + "|Open in Studio>"
	}
	val := n.RunID + "|" + n.CallID
	g.mu.Lock()
	g.approvalPosts[val] = approvalPost{ws: ws, channel: cfg.ApprovalsChannel, what: what}
	g.mu.Unlock()
	ts, postErr := g.postSlackMessageErr(cfg, cfg.ApprovalsChannel, "", "Approval needed for "+n.ToolName, []map[string]any{
		{"type": "section", "text": map[string]any{"type": "mrkdwn", "text": text}},
		{"type": "actions", "elements": []map[string]any{
			{"type": "button", "action_id": "yaaf_approve", "style": "primary", "value": val, "text": map[string]any{"type": "plain_text", "text": "Approve"}},
			{"type": "button", "action_id": "yaaf_reject", "style": "danger", "value": val, "text": map[string]any{"type": "plain_text", "text": "Reject"}},
		}},
	})
	g.mu.Lock()
	post, waiting := g.approvalPosts[val]
	switch {
	case ts == "" || !waiting || post.outcome != "":
		delete(g.approvalPosts, val)
	default:
		post.ts = ts
		g.approvalPosts[val] = post
	}
	g.mu.Unlock()
	switch {
	case ts == "":
		log.Printf("channels: workspace %s: couldn't post the approval for run %s to Slack channel %s: %v", ws, n.RunID, cfg.ApprovalsChannel, postErr)
	case post.outcome != "":
		// Answered while the message was on its way.
		g.setSlackMessage(cfg, cfg.ApprovalsChannel, ts, post.outcome)
	}
}

func (g *Gateway) forgetApprovalPost(runID, callID string) (approvalPost, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	post, ok := g.approvalPosts[runID+"|"+callID]
	delete(g.approvalPosts, runID+"|"+callID)
	return post, ok
}

// ApprovalAnswered replaces the message that AnnounceApproval posted with the outcome, so
// the buttons go. reason is the one the answer came with.
func (g *Gateway) ApprovalAnswered(runID, callID string, approved bool, reason string) {
	key := runID + "|" + callID
	g.mu.RLock()
	post, ok := g.approvalPosts[key]
	c := g.slack[post.ws]
	g.mu.RUnlock()
	if !ok {
		return
	}
	outcome := "*Rejected*"
	if approved {
		outcome = "*Approved*"
	}
	// The API refuses reasons that begin like this one (ReservedApprovalReason), so only
	// a press in Slack gets a name here.
	if user, ok := strings.CutPrefix(reason, slackReasonPrefix); ok && slackUserID.MatchString(user) {
		outcome += " by <@" + user + ">"
	} else if !approved && reason != "" && !ok {
		outcome += " (" + slackText(shortenTo(reason, 200)) + ")"
	}
	outcome += ": " + post.what
	g.rememberApprovalOutcome(key, outcome)
	g.mu.Lock()
	post, ok = g.approvalPosts[key]
	if ok && post.ts == "" {
		// Slack hasn't taken the message yet. AnnounceApproval shows the outcome when it has.
		post.outcome = outcome
		g.approvalPosts[key] = post
		g.mu.Unlock()
		return
	}
	delete(g.approvalPosts, key)
	g.mu.Unlock()
	if ok && c != nil {
		g.setSlackMessage(*c, post.channel, post.ts, outcome)
	}
}

const slackReasonPrefix = "Resolved in Slack by "

var slackUserID = regexp.MustCompile(`^[UW][A-Z0-9_]{1,20}$`)

// ReservedApprovalReason says whether a reason reads like the one a press in Slack gives.
// Only the gateway may give such a reason: the approvals channel shows the name in it.
func ReservedApprovalReason(reason string) bool {
	return strings.HasPrefix(strings.TrimSpace(reason), slackReasonPrefix)
}

func shortenTo(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return strings.ToValidUTF8(s[:n], "") + "…"
}

// setSlackMessage replaces a message's text and takes its buttons away.
func (g *Gateway) setSlackMessage(cfg SlackConfig, channel, ts, text string) {
	if ts == "" {
		return
	}
	b, _ := json.Marshal(map[string]any{
		"channel": channel,
		"ts":      ts,
		"text":    text,
		"blocks":  []map[string]any{{"type": "section", "text": map[string]any{"type": "mrkdwn", "text": text}}},
	})
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, cfg.APIBaseURL+"/chat.update", bytes.NewReader(b))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+cfg.BotToken)
	resp, err := g.clientFor(cfg.workspace).Do(req)
	if err == nil {
		resp.Body.Close()
	}
}

// latePressWait is how long a press on a message that no instance tracks waits before
// the message is read. Two people can press at almost the same moment and reach two
// instances: the wait lets the outcome that the other instance is about to show
// arrive first, so that the note below never replaces who answered.
var latePressWait = 3 * time.Second

// closeStaleApprovalMessage handles a press on a request that no longer waits and that
// no instance tracks. If the message still shows its buttons after the wait, they go
// and a note is added below what it said. Otherwise only the person who pressed is
// told.
func (g *Gateway) closeStaleApprovalMessage(cfg SlackConfig, channel, ts, user string) {
	const gone = "This request is no longer waiting for an answer."
	time.Sleep(latePressWait)
	if text, open := g.slackMessageWithButtons(cfg, channel, ts); open {
		g.setSlackMessage(cfg, channel, ts, text+"\n_"+gone+"_")
		return
	}
	g.postSlackEphemeral(cfg, channel, user, gone)
}
