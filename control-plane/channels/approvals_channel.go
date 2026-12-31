package channels

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"regexp"
	"strings"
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
		return errors.New("approvals channel: give the channel's id, such as C0123ABCD; Slack shows it at the end of the channel's details")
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
	ts := g.postSlackMessage(cfg, cfg.ApprovalsChannel, "", "Approval needed for "+n.ToolName, []map[string]any{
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
		log.Printf("channels: workspace %s: couldn't post the approval for run %s to Slack channel %s", ws, n.RunID, cfg.ApprovalsChannel)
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
	if user, ok := strings.CutPrefix(reason, slackReasonPrefix); ok {
		outcome += " by <@" + slackText(user) + ">"
	} else if !approved && reason != "" {
		outcome += " (" + slackText(shortenTo(reason, 200)) + ")"
	}
	outcome += ": " + post.what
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
