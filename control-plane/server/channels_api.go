package server

// Slack and Teams settings. Every workspace connects its own apps; the operator's
// workspace keeps the webhook paths and storage keys from before there were others.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/kimayatech/yaaf/control-plane/broker"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/kimayatech/yaaf/control-plane/channels"
	"github.com/kimayatech/yaaf/control-plane/enterprise"
)

// channelAgentsExist checks that the default agent and every routed agent exist, and
// that p may use them.
func (s *Server) channelAgentsExist(w http.ResponseWriter, p enterprise.Principal, defaultAgentID string, routes []channels.Route) bool {
	if strings.TrimSpace(defaultAgentID) == "" {
		writeErr(w, http.StatusBadRequest, "defaultAgentId is required")
		return false
	}
	ids := []string{defaultAgentID}
	for _, rt := range routes {
		ids = append(ids, rt.AgentID)
	}
	ws := s.ownTenant(p)
	for _, id := range ids {
		if id == "" {
			continue
		}
		// The operator's own app may serve agents of any workspace.
		rec, found := s.Store.GetAgent(id)
		if !found || (ws != channels.DefaultWorkspace && agentTenant(rec) != ws) {
			writeErr(w, http.StatusBadRequest, fmt.Sprintf("agent %q not found", id))
			return false
		}
	}
	return true
}

// POST /v1/channels/slack/config connects the selected workspace's Slack app.
// DELETE disconnects it.
func (s *Server) handleSlackConfig(w http.ResponseWriter, r *http.Request) {
	var cfg channels.SlackConfig
	s.handleChannelConfig(w, r, "slack", &cfg, func() (string, []channels.Route) { return cfg.DefaultAgentID, cfg.Routes },
		func(ws string) error {
			// The approvals channel has its own call; saving the app keeps it.
			cfg.ApprovalsChannel = ""
			if cur, _ := s.Channels.ConfigsFor(ws); cur != nil {
				cfg.ApprovalsChannel = cur.ApprovalsChannel
			}
			_, err := s.Channels.ConfigureSlackFor(ws, cfg)
			return err
		})
}

// POST /v1/channels/teams/config connects the selected workspace's Teams bot.
// DELETE disconnects it.
func (s *Server) handleTeamsConfig(w http.ResponseWriter, r *http.Request) {
	var cfg channels.TeamsConfig
	s.handleChannelConfig(w, r, "teams", &cfg, func() (string, []channels.Route) { return cfg.DefaultAgentID, cfg.Routes },
		func(ws string) error { _, err := s.Channels.ConfigureTeamsFor(ws, cfg); return err })
}

func (s *Server) handleChannelConfig(w http.ResponseWriter, r *http.Request, channel string, cfg any,
	agents func() (string, []channels.Route), configure func(ws string) error) {
	if r.Method != http.MethodPost && r.Method != http.MethodDelete {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	p, ok := s.authorize(w, r, enterprise.RoleAdmin)
	if !ok {
		return
	}
	ws := s.ownTenant(p)
	if r.Method == http.MethodDelete {
		if err := s.removeChannel(r.Context(), ws, channel); err != nil {
			log.Printf("server: disconnecting %s of workspace %s: %v", channel, ws, err)
			writeErr(w, http.StatusServiceUnavailable, "couldn't disconnect the channel; try again")
			return
		}
		s.Governance.RecordAudit(p, "channel.disconnected", channel, nil)
		writeJSON(w, http.StatusOK, map[string]any{"status": "disconnected", "channel": channel})
		return
	}
	if err := json.NewDecoder(r.Body).Decode(cfg); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	defaultAgent, routes := agents()
	if !s.channelAgentsExist(w, p, defaultAgent, routes) {
		return
	}
	if err := s.changeChannel(r.Context(), ws, channel, func() error { return configure(ws) }); err != nil {
		s.writeChannelErr(w, err)
		return
	}
	s.Governance.RecordAudit(p, "channel.configured", channel, map[string]any{"defaultAgentId": defaultAgent})
	writeJSON(w, http.StatusOK, map[string]any{"status": "configured", "channel": channel})
}

func (s *Server) writeChannelErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, errChannelStore):
		log.Printf("server: %v", err)
		writeErr(w, http.StatusServiceUnavailable, "couldn't save the channel settings; try again")
	case errors.Is(err, channels.ErrNotConfigured):
		writeErr(w, http.StatusConflict, err.Error())
	default:
		writeErr(w, http.StatusBadRequest, err.Error())
	}
}

// PUT /v1/channels/{slack|teams}/routes — which agent answers where, without
// re-entering credentials. Body: {"defaultAgentId": "...", "routes": [{"match", "agentId", "label"}]}.
func (s *Server) handleChannelRoutes(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPut {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	p, ok := s.authorize(w, r, enterprise.RoleAdmin)
	if !ok {
		return
	}
	ws := s.ownTenant(p)
	channel := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/v1/channels/"), "/routes")
	var body struct {
		DefaultAgentID string           `json:"defaultAgentId"`
		Routes         []channels.Route `json:"routes"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
		return
	}
	s.RestoreChannels()
	st := s.channelStatus(ws, channel)
	if !st.Configured {
		writeErr(w, http.StatusConflict, "set up the "+channel+" channel before linking agents")
		return
	}
	def := body.DefaultAgentID
	if def == "" {
		def = st.DefaultAgentID
	}
	if !s.channelAgentsExist(w, p, def, body.Routes) {
		return
	}
	if err := s.changeChannel(r.Context(), ws, channel, func() error {
		return s.Channels.SetRoutes(ws, channel, body.DefaultAgentID, body.Routes)
	}); err != nil {
		s.writeChannelErr(w, err)
		return
	}
	s.Governance.RecordAudit(p, "channel.routes_updated", channel, map[string]any{
		"defaultAgentId": def, "routes": len(body.Routes),
	})
	writeJSON(w, http.StatusOK, s.channelStatus(ws, channel))
}

func (s *Server) channelStatus(ws, channel string) channels.ChannelStatus {
	for _, st := range s.Channels.Status(ws) {
		if st.Channel == channel {
			return st
		}
	}
	return channels.ChannelStatus{Channel: channel}
}

// ---------------------------------------------------------------------------
// Storage
// ---------------------------------------------------------------------------

// State kind for channel configs in the Governance Persistence.
const stateChannel = "channel"

var errChannelStore = errors.New("storing a channel")

// storedChannel is how the configs of workspaces other than the operator's are kept:
// the config itself has credentials, so it goes into the vault. SavedAt changes with
// every save, which tells other instances to read it again.
type storedChannel struct {
	SavedAt time.Time `json:"savedAt"`
}

func channelStateID(ws, channel string) string {
	if ws == channels.DefaultWorkspace {
		return channel
	}
	return channel + "/" + ws
}

// channelSecretName is under the prefix that Vault.PurgeTenant removes.
func channelSecretName(ws, channel string) string {
	return "__tenant:" + ws + ":channel:" + channel
}

// currentChannel is the config in use as JSON, or nil.
func (s *Server) currentChannel(ws, channel string) []byte {
	sc, tc := s.Channels.ConfigsFor(ws)
	var b []byte
	switch {
	case channel == "slack" && sc != nil:
		b, _ = json.Marshal(sc)
	case channel == "teams" && tc != nil:
		b, _ = json.Marshal(tc)
	}
	return b
}

// saveChannelLocked stores the config in use so that a restart keeps it.
func (s *Server) saveChannelLocked(pst enterprise.Persistence, ws, channel string) error {
	b := s.currentChannel(ws, channel)
	if ws != channels.DefaultWorkspace {
		if s.Vault == nil {
			return errors.New("no vault to keep the credentials in")
		}
		if err := s.Vault.StoreWorkspaceSecret(channelSecretName(ws, channel), string(b), ""); err != nil {
			return err
		}
		b, _ = json.Marshal(storedChannel{SavedAt: time.Now().UTC()})
	}
	id := channelStateID(ws, channel)
	if err := pst.SaveState(stateChannel, id, b); err != nil {
		return err
	}
	s.channelsApplied[id] = canonicalJSON(b)
	return nil
}

// canonicalJSON makes stored JSON comparable: Postgres doesn't keep its formatting.
func canonicalJSON(b []byte) string {
	var v any
	if json.Unmarshal(b, &v) != nil {
		return string(b)
	}
	out, _ := json.Marshal(v)
	return string(out)
}

// lockChannel lets one instance at a time change a channel.
func (s *Server) lockChannel(ctx context.Context, ws, channel string) (unlock func(), err error) {
	unlock, err = s.Broker.LockThread(ctx, "channel-config:"+channelStateID(ws, channel))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", errChannelStore, err)
	}
	return unlock, nil
}

// changeChannel changes a workspace's Slack or Teams config and stores it.
func (s *Server) changeChannel(ctx context.Context, ws, channel string, change func() error) error {
	unlock, err := s.lockChannel(ctx, ws, channel)
	if err != nil {
		return err
	}
	defer unlock()
	s.channelsMu.Lock()
	defer s.channelsMu.Unlock()
	s.Channels.SetAllowPrivateURLs(s.AllowPrivateProbes)
	pst := s.Governance.Persistence()
	if pst != nil {
		// Another instance may have changed it since.
		if err := s.restoreChannelsLocked(pst, channelStateID(ws, channel)); err != nil {
			return fmt.Errorf("%w: %v", errChannelStore, err)
		}
	}
	before := s.currentChannel(ws, channel)
	if err := change(); err != nil {
		return err
	}
	if pst == nil {
		return nil
	}
	if err := s.saveChannelLocked(pst, ws, channel); err != nil {
		// Not saved, so not in use either, nor after a restart.
		if ws != channels.DefaultWorkspace && s.Vault != nil {
			var undo error
			if before == nil {
				_, undo = s.Vault.RemoveWorkspaceSecret(channelSecretName(ws, channel))
			} else {
				undo = s.Vault.StoreWorkspaceSecret(channelSecretName(ws, channel), string(before), "")
			}
			if undo != nil {
				log.Printf("server: undoing a change to the stored %s of workspace %s: %v", channel, ws, undo)
			}
		}
		if before == nil {
			s.Channels.Remove(ws, channel)
		} else if err := s.applyChannel(ws, channel, before); err != nil {
			log.Printf("server: undoing a change to %s of workspace %s: %v", channel, ws, err)
		}
		return fmt.Errorf("%w: %s of workspace %s: %v", errChannelStore, channel, ws, err)
	}
	return nil
}

// removeChannel disconnects a channel and deletes its credentials.
func (s *Server) removeChannel(ctx context.Context, ws, channel string) error {
	unlock, err := s.lockChannel(ctx, ws, channel)
	if err != nil {
		return err
	}
	defer unlock()
	s.channelsMu.Lock()
	defer s.channelsMu.Unlock()
	id := channelStateID(ws, channel)
	if pst := s.Governance.Persistence(); pst != nil {
		if err := pst.DeleteState(stateChannel, id); err != nil {
			return err
		}
	}
	delete(s.channelsApplied, id)
	s.Channels.Remove(ws, channel)
	if ws != channels.DefaultWorkspace && s.Vault != nil {
		if _, err := s.Vault.RemoveWorkspaceSecret(channelSecretName(ws, channel)); err != nil {
			return err
		}
	}
	return nil
}

// purgeChannels removes the Slack and Teams setup of a workspace being deleted.
func (s *Server) purgeChannels(ctx context.Context, ws string) error {
	for _, ch := range []string{"slack", "teams"} {
		if err := s.removeChannel(ctx, ws, ch); err != nil {
			return err
		}
	}
	return s.Channels.ForgetConversations(ws)
}

// applyChannel puts a stored config into use.
func (s *Server) applyChannel(ws, channel string, raw []byte) error {
	if cur := s.currentChannel(ws, channel); cur != nil && canonicalJSON(cur) == canonicalJSON(raw) {
		return nil
	}
	// nil routes and empty secrets would keep the current ones.
	if channel == "slack" {
		var c channels.SlackConfig
		if err := json.Unmarshal(raw, &c); err != nil {
			return err
		}
		if c.Routes == nil {
			c.Routes = []channels.Route{}
		}
		_, err := s.Channels.ConfigureSlackFor(ws, c)
		return err
	}
	var c channels.TeamsConfig
	if err := json.Unmarshal(raw, &c); err != nil {
		return err
	}
	if c.Routes == nil {
		c.Routes = []channels.Route{}
	}
	_, err := s.Channels.ConfigureTeamsFor(ws, c)
	return err
}

// RestoreChannels brings the Slack and Teams configs in line with the stored ones. Call
// it after Governance.UsePersistence.
func (s *Server) RestoreChannels() {
	pst := s.Governance.Persistence()
	if pst == nil {
		return
	}
	s.channelsMu.Lock()
	defer s.channelsMu.Unlock()
	_ = s.restoreChannelsLocked(pst, "") // logged, and tried again on the next refresh
}

// restoreChannelsLocked applies what is stored. It returns an error when that can't be
// read, for one channel only if it is the one named by want.
func (s *Server) restoreChannelsLocked(pst enterprise.Persistence, want string) (failed error) {
	s.Channels.SetAllowPrivateURLs(s.AllowPrivateProbes)
	all, err := pst.ListState(stateChannel)
	if err != nil {
		log.Printf("server: reading the channels: %v", err)
		return err
	}
	for id, b := range all {
		if s.channelsApplied[id] == canonicalJSON(b) {
			continue
		}
		channel, ws, ok := strings.Cut(id, "/")
		if !ok {
			ws = channels.DefaultWorkspace
		}
		if channel != "slack" && channel != "teams" {
			continue
		}
		raw := b
		if ws != channels.DefaultWorkspace {
			if s.Vault == nil {
				continue
			}
			v, found, err := s.Vault.GetWorkspaceSecretStrict(context.Background(), channelSecretName(ws, channel))
			if err != nil || !found {
				log.Printf("server: reading %s of workspace %s: found %v, %v", channel, ws, found, err)
				if err != nil && id == want {
					failed = err
				}
				continue // tried again on the next refresh
			}
			raw = []byte(v)
		}
		if err := s.applyChannel(ws, channel, raw); err != nil {
			log.Printf("server: restoring %s of workspace %s: %v", channel, ws, err)
		}
		s.channelsApplied[id] = canonicalJSON(b)
	}
	for id := range s.channelsApplied {
		if _, ok := all[id]; ok {
			continue
		}
		channel, ws, ok := strings.Cut(id, "/")
		if !ok {
			ws = channels.DefaultWorkspace
		}
		s.Channels.Remove(ws, channel) // disconnected on another instance
		delete(s.channelsApplied, id)
	}
	return failed
}

// channelRefresh is how often WatchChannels looks.
var channelRefresh = 5 * time.Second

// WatchChannels picks up channel settings changed on other instances, until ctx ends.
func (s *Server) WatchChannels(ctx context.Context) {
	t := time.NewTicker(channelRefresh)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.RestoreChannels()
		}
	}
}

// PUT /v1/channels/slack/approvals — the Slack channel that hears about tool calls waiting
// for a person. Body: {"channel": "C0123ABCD"}; an empty channel turns the messages off.
func (s *Server) handleSlackApprovalsChannel(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPut {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	p, ok := s.authorize(w, r, enterprise.RoleAdmin)
	if !ok {
		return
	}
	ws := s.ownTenant(p)
	var body struct {
		Channel string `json:"channel"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
		return
	}
	s.RestoreChannels()
	if !s.channelStatus(ws, "slack").Configured {
		writeErr(w, http.StatusConflict, "set up the slack channel before choosing where approvals go")
		return
	}
	// A channel the app can't post to would lose every approval without a word, so the
	// app posts a line there first.
	if strings.TrimSpace(body.Channel) != "" {
		if err := s.Channels.CheckApprovalsChannel(ws, body.Channel); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	if err := s.changeChannel(r.Context(), ws, "slack", func() error {
		return s.Channels.SetApprovalsChannel(ws, body.Channel)
	}); err != nil {
		s.writeChannelErr(w, err)
		return
	}
	s.Governance.RecordAudit(p, "channel.approvals_updated", "slack", map[string]any{"channel": strings.TrimSpace(body.Channel)})
	writeJSON(w, http.StatusOK, s.channelStatus(ws, "slack"))
}

// announceApproval tells the workspace's approvals channel about a tool call that waits
// for a person. A run that was started from Slack or Teams asks in its own conversation.
func (s *Server) announceApproval(rec RunRecord, pa broker.PendingApproval) {
	// A conversation follows its run until the end, unless this server restarted and went
	// on with the run. Then the approvals channel is where the request can be seen.
	// A run whose approvals only the team answers always asks in the channel: its own
	// conversation shows no buttons.
	if rec.FromChannel && s.Channels.Following(rec.ID) && !rec.StaffApprovals {
		return // if it can't be shown there, OnAskFailed posts it
	}
	s.postApproval(rec, channels.ApprovalNotice{RunID: pa.RunID, CallID: pa.CallID, ToolName: pa.ToolName, Args: pa.Args})
}

// postApproval posts a call that waits for a person to the workspace's approvals channel.
func (s *Server) postApproval(rec RunRecord, n channels.ApprovalNotice) {
	if a, ok := s.Store.GetAgent(rec.AgentID); ok {
		if v, ok := a.Versions[a.LatestVersion]; ok {
			n.AgentName = v.Metadata.Name
		}
	}
	if base := strings.TrimRight(s.PublicURL, "/"); base != "" {
		n.InboxURL = base + "/approvals"
	}
	go s.Channels.AnnounceApproval(tenantOfRun(rec), n)
}

// onChannelApproval records who answered an approval with a button in Slack or Teams.
func (s *Server) onChannelApproval(ws, channel, user, runID, callID string, approved bool) {
	tenant := ws
	if rec, ok := s.getRun(runID); ok {
		tenant = tenantOfRun(rec)
	}
	s.approvalReadings.Delete(tenant)
	s.Governance.RecordAudit(enterprise.Principal{TenantID: tenant, Subject: channel + ":" + user}, "approval.resolved", runID+"/"+callID,
		map[string]any{"approved": approved, "via": channel})
}
