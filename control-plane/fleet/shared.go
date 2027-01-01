package fleet

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/kimayatech/yaaf/control-plane/broker"
	"github.com/kimayatech/yaaf/protocol"
	"github.com/kimayatech/yaaf/runtime/mcpproxy"
	"github.com/kimayatech/yaaf/spec"
)

// Several control-plane instances share one fleet. An agent plane's stream ends at one of
// them, a run on it is started by another, and the agent plane's requests about that run
// reach any of them. So:
//
//   - What must outlive an instance is in the StateStore: clusters as they were deployed
//     or last connected, whether they drain, and deployments with their logs.
//   - What is true only while an instance lives is announced through Redis: the streams it
//     holds and the runs it started. The others pass commands and events to it.

// StateStore keeps records that every instance can read. enterprise.Persistence is one.
type StateStore interface {
	SaveState(kind, id string, data []byte) error
	DeleteState(kind, id string) error
	GetState(kind, id string) ([]byte, bool, error)
	ListState(kind string) (map[string][]byte, error)
}

const (
	stateCluster    = "fleet_cluster"
	stateVertex     = "fleet_vertex" // what Fleet shows of a Vertex cluster; the vault has the rest
	stateDeployment = "fleet_deployment"

	streamList = "yaaf:cluster-streams" // "<cluster>|<stream>" -> streamInfo
	runList    = "yaaf:cluster-runs"    // run -> runInfo

	callDispatch = "cluster-dispatch"
	callRun      = "cluster-run"
)

var (
	// clusterSyncTTL is how long an instance may show what it last read.
	clusterSyncTTL = time.Second
	// reconnectWait is how long a new run waits for an agent plane whose stream just
	// ended, for example because the instance that held it was replaced.
	reconnectWait = 15 * time.Second
	// approvalGrace is how long an approval outlives the request that waits for it,
	// so the agent plane can ask again through another instance.
	approvalGrace = 10 * time.Second
	// maxDeploymentAge is when a deployment still marked as running was interrupted.
	maxDeploymentAge = time.Hour
)

type streamInfo struct {
	Instance    string    `json:"instance"`
	ConnectedAt time.Time `json:"connectedAt"`
	// Accounts: the agent plane knows customer accounts. Older ones don't, and would ask
	// for the memory of someone else with the same user id.
	Accounts bool `json:"accounts,omitempty"`
	Long     bool `json:"long,omitempty"` // the agent plane knows long-running runs
	// Environments: the agent plane knows sandbox environments.
	Environments bool `json:"environments,omitempty"`
	Repositories bool `json:"repositories,omitempty"` // and runs with Git repositories
	// Harnesses is what the agent plane can do on other harnesses than Claude's: 1 is
	// environments and repositories, 2 also long-running runs. 3 is lead agents of a piece of
	// work, on any harness.
	Harnesses int `json:"harnessLevel,omitempty"`
	// EnvironmentsOnHarnesses is Harnesses >= 1, for instances of a version that knows only that.
	EnvironmentsOnHarnesses bool `json:"harnesses,omitempty"`
	// Plane is the agent plane's process.
	Plane string `json:"plane,omitempty"`
}

// runInfo says who runs what where. It holds ids only.
type runInfo struct {
	Instance  string `json:"instance"`
	ClusterID string `json:"clusterId"`
	TenantID  string `json:"tenantId"`
	EndUserID string `json:"endUserId"`
	AccountID string `json:"accountId,omitempty"`
	ThreadID  string `json:"threadId"`
	AgentID   string `json:"agentId"`
	// Repositories are what the run's agent plane may ask credentials for.
	Repositories []spec.Repository `json:"repositories,omitempty"`
}

// PendingRun says who a run is for.
type PendingRun = runInfo

// AttachState makes st the source of truth for clusters and deployments. Call it before
// serving requests.
func (m *Manager) AttachState(st StateStore) {
	m.mu.Lock()
	m.state = st
	m.mu.Unlock()
}

// AttachPeers connects this instance's fleet with the other instances'.
func (m *Manager) AttachPeers(p *broker.Peers) {
	m.mu.Lock()
	m.peers = p
	m.mu.Unlock()
	p.Handle(callDispatch, m.answerDispatch)
	p.Handle(callRun, m.answerRunCall)
}

func (m *Manager) shared() (StateStore, *broker.Peers) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.state, m.peers
}

/* ---- Clusters ---- */

func saveJSON(st StateStore, kind, id string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return st.SaveState(kind, id, b)
}

// saveCluster records a cluster as it is without a stream.
func (m *Manager) saveCluster(info ClusterInfo) error {
	st, _ := m.shared()
	if st == nil {
		return nil
	}
	if info.Mode == "byoc" && (info.Status == "online" || info.Status == "draining") {
		info.Status = "offline"
	}
	return saveJSON(st, stateCluster, info.ID, info)
}

// changeCluster applies change to a cluster's record, if it has one.
func (m *Manager) changeCluster(id string, change func(*ClusterInfo)) error {
	st, _ := m.shared()
	if st == nil {
		return nil
	}
	raw, ok, err := st.GetState(stateCluster, id)
	if err != nil || !ok {
		return err
	}
	var info ClusterInfo
	if err := json.Unmarshal(raw, &info); err != nil {
		return err
	}
	change(&info)
	return m.saveCluster(info)
}

// syncClusters brings m.clusters up to date with the other instances.
func (m *Manager) syncClusters(force bool) {
	m.mu.Lock()
	st, peers := m.state, m.peers
	if st == nil || (!force && time.Since(m.clustersSynced) < clusterSyncTTL) {
		m.mu.Unlock()
		return
	}
	started := time.Now()
	m.clustersSynced = started
	m.mu.Unlock()

	records, err := st.ListState(stateCluster)
	if err != nil {
		log.Printf("fleet: list clusters: %v", err)
		return
	}
	live := map[string]streamInfo{}
	if peers != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		streams, err := m.announcedStreams(ctx, peers, "")
		cancel()
		if err != nil {
			log.Printf("fleet: list connected clusters: %v", err)
			return // what we knew is a better guess than "offline"
		}
		for _, s := range streams {
			if s.ConnectedAt.After(live[s.cluster].ConnectedAt) {
				live[s.cluster] = s.streamInfo
			}
		}
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	for id, raw := range records {
		var info ClusterInfo
		if json.Unmarshal(raw, &info) != nil {
			continue
		}
		if id == "local" {
			if m.localInfo != nil && !m.localChanged.After(started) {
				m.setLocalDrainingLocked(info.Draining)
			}
			continue
		}
		rc, known := m.clusters[id]
		if known && (rc.vertex || rc.changed.After(started)) {
			continue
		}
		if !known {
			rc = &remoteCluster{}
			m.clusters[id] = rc
		}
		if s, connected := live[id]; rc.stream != nil && rc.stream.open() {
			info.Status, info.ConnectedAt, info.LastSeenAt = "online", rc.stream.connectedAt, rc.info.LastSeenAt
		} else if connected {
			info.Status, info.ConnectedAt, info.LastSeenAt = "online", s.ConnectedAt, time.Now().UTC()
		}
		if info.Draining && info.Status == "online" {
			info.Status = "draining"
		}
		rc.info = info
	}
	for id, rc := range m.clusters {
		if _, ok := records[id]; !ok && !rc.vertex && !rc.changed.After(started) {
			delete(m.clusters, id)
		}
	}
}

func (m *Manager) setLocalDrainingLocked(draining bool) {
	m.localInfo.Draining = draining
	m.localInfo.Status = "online"
	if draining {
		m.localInfo.Status = "draining"
	}
}

// lockDeploys keeps two deployments, on any instance, from passing the same checks at once.
func (m *Manager) lockDeploys() (unlock func(), err error) {
	m.deployMu.Lock()
	_, peers := m.shared()
	if peers == nil {
		return m.deployMu.Unlock, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	for {
		release, ok, err := peers.TakeSlot(ctx, "yaaf:fleet-deploy", 1)
		if ok {
			return func() { release(); m.deployMu.Unlock() }, nil
		}
		if err == nil {
			select {
			case <-time.After(100 * time.Millisecond):
				continue
			case <-ctx.Done():
				err = ctx.Err()
			}
		}
		m.deployMu.Unlock()
		return nil, fmt.Errorf("%w: another deployment is being registered: %v", ErrTokenStore, err)
	}
}

// PurgeTenant forgets what is stored about a deleted workspace's deployments.
func (m *Manager) PurgeTenant(tenantID string) error {
	t := normalizeFleetTenant(tenantID)
	for _, j := range m.ListDeployments() {
		if normalizeFleetTenant(j.TenantID) != t {
			continue
		}
		if err := m.deleteDeployment(j.ID); err != nil {
			return err
		}
	}
	return nil
}

/* ---- Deployments ---- */

// deploymentLocked returns the job to change, loading it when another instance started it.
func (m *Manager) changeDeployment(id string, change func(*DeploymentJob)) {
	m.mu.Lock()
	job, ok := m.deployments[id]
	st := m.state
	if !ok && st != nil {
		m.mu.Unlock()
		raw, found, err := st.GetState(stateDeployment, id)
		var stored DeploymentJob
		m.mu.Lock()
		if err == nil && found && json.Unmarshal(raw, &stored) == nil {
			if job, ok = m.deployments[id]; !ok {
				job, ok = &stored, true
				m.deployments[id] = job
			}
		}
	}
	if !ok {
		m.mu.Unlock()
		return
	}
	change(job)
	job.UpdatedAt = time.Now().UTC()
	snapshot := cloneDeployment(job)
	m.mu.Unlock()
	if st != nil {
		if err := saveJSON(st, stateDeployment, id, snapshot); err != nil {
			log.Printf("fleet: save deployment %s: %v", id, err)
		}
	}
}

func (m *Manager) deleteDeployment(id string) error {
	st, _ := m.shared()
	if st != nil {
		if err := st.DeleteState(stateDeployment, id); err != nil {
			return err
		}
	}
	m.mu.Lock()
	delete(m.deployments, id)
	m.mu.Unlock()
	return nil
}

// allDeployments merges the stored deployments with the ones running here, whose record
// may be behind.
func (m *Manager) allDeployments() map[string]DeploymentJob {
	out := map[string]DeploymentJob{}
	st, _ := m.shared()
	stored := false
	if st != nil {
		raw, err := st.ListState(stateDeployment)
		if err != nil {
			log.Printf("fleet: list deployments: %v", err)
		}
		stored = err == nil
		for id, b := range raw {
			var j DeploymentJob
			if json.Unmarshal(b, &j) == nil {
				if j.Status == "running" && time.Since(j.CreatedAt) > maxDeploymentAge {
					j.Status, j.Error = "failed", "the control plane stopped during this deployment; delete the cluster and deploy it again"
				}
				out[id] = j
			}
		}
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	for id, j := range m.deployments {
		if j.Status == "running" || !stored {
			out[id] = cloneDeployment(j)
		}
	}
	return out
}

/* ---- Streams ---- */

// clusterStream is an agent plane's open connection to this instance.
type clusterStream struct {
	id           string
	connectedAt  time.Time
	accounts     bool // see streamInfo
	long         bool
	environments bool
	repositories bool
	harnesses    int
	plane        string
	cmds         chan streamCommand
	gone         chan struct{} // closed when the connection ends
}

type streamCommand struct {
	cmd  DispatchRunCommand
	sent chan error
}

func (s *clusterStream) open() bool {
	select {
	case <-s.gone:
		return false
	default:
		return true
	}
}

var (
	// ErrNotConnected means that a cluster can't have got what was sent to it.
	ErrNotConnected = errors.New("not connected")
	errStreamFull   = errors.New("command queue full")
)

// send writes a command to the agent plane. ErrNotConnected means it can't have arrived.
func (s *clusterStream) send(ctx context.Context, cmd DispatchRunCommand) error {
	c := streamCommand{cmd: cmd, sent: make(chan error, 1)}
	full := time.NewTimer(10 * time.Second)
	defer full.Stop()
	select {
	case s.cmds <- c:
	case <-s.gone:
		return ErrNotConnected
	case <-ctx.Done():
		return ctx.Err()
	case <-full.C:
		return errStreamFull
	}
	select {
	case err := <-c.sent:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

type announcedStream struct {
	streamInfo
	cluster, id string
}

// announcedStreams lists the connections of a cluster ("" for all) to any instance.
func (m *Manager) announcedStreams(ctx context.Context, peers *broker.Peers, cluster string) ([]announcedStream, error) {
	raw, err := peers.Announced(ctx, streamList)
	if err != nil {
		return nil, err
	}
	var out []announcedStream
	for key, v := range raw {
		i := strings.LastIndex(key, "|")
		if i < 0 || (cluster != "" && key[:i] != cluster) {
			continue
		}
		s := announcedStream{cluster: key[:i], id: key[i+1:]}
		if json.Unmarshal([]byte(v), &s.streamInfo) == nil {
			out = append(out, s)
		}
	}
	return out, nil
}

// CloseStreams makes connected agent planes move to another instance, because this one is
// shutting down. Runs keep going. Without other instances it does nothing.
func (m *Manager) CloseStreams() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.peers == nil || m.closing {
		return
	}
	m.closing = true
	close(m.closed)
}

type dispatchCall struct {
	ClusterID string             `json:"clusterId"`
	StreamID  string             `json:"streamId"`
	Command   DispatchRunCommand `json:"command"`
}

type dispatchAnswer struct {
	NotConnected bool   `json:"notConnected,omitempty"`
	Error        string `json:"error,omitempty"`
}

// deliver sends a command over the cluster's newest connection, wherever that is. A run for
// a customer account's user goes only to an agent plane that knows accounts.
func (m *Manager) deliver(ctx context.Context, clusterID string, cmd DispatchRunCommand) error {
	_, peers := m.shared()
	deadline := time.Now()
	if peers != nil {
		deadline = deadline.Add(reconnectWait)
	}
	offline := fmt.Errorf("byoc cluster %q is %w", clusterID, ErrNotConnected)
	tried := map[string]bool{} // connections that turned out to be gone
	for {
		tooOld := false
		m.mu.RLock()
		var local *clusterStream
		if rc := m.clusters[clusterID]; rc != nil && rc.stream != nil && rc.stream.open() {
			local = rc.stream
		}
		m.mu.RUnlock()
		if local != nil && !canRun(local.announced(clusterID).streamInfo, cmd) {
			local, tooOld = nil, true
		}
		if local != nil && cmd.toPlane != "" && local.plane != cmd.toPlane {
			local = nil
		}
		var best announcedStream
		if local != nil {
			best = local.announced(clusterID)
		}
		if peers != nil {
			streams, err := m.announcedStreams(ctx, peers, clusterID)
			if err != nil && local == nil && ctx.Err() != nil {
				return fmt.Errorf("%w: %w", offline, ctx.Err())
			}
			if err != nil && local == nil {
				return fmt.Errorf("find the connection of cluster %q: %w", clusterID, err)
			}
			for _, s := range streams {
				if cmd.toPlane != "" && s.Plane != cmd.toPlane {
					continue
				}
				if !canRun(s.streamInfo, cmd) {
					tooOld = true
					continue
				}
				if !tried[s.id] && s.ConnectedAt.After(best.ConnectedAt) {
					best = s
				}
			}
		}
		if best.id == "" && tooOld {
			return errOldPlane(clusterID, cmd)
		}
		if best.id != "" && cmd.sending != nil {
			cmd.sending(best.Plane) // first, because its events can arrive before we return
		}
		err := ErrNotConnected
		switch {
		case best.id == "" || tried[best.id]:
		case local != nil && best.id == local.id:
			err = local.send(ctx, cmd)
		case best.Instance == peers.ID: // ended, and about to be taken off the list
		default:
			err = m.dispatchOnPeer(ctx, peers, best, cmd)
		}
		if errors.Is(err, errStreamFull) {
			return fmt.Errorf("byoc cluster %q command queue full", clusterID)
		}
		if !errors.Is(err, ErrNotConnected) {
			return err
		}
		if best.id != "" {
			tried[best.id] = true
		}
		if !time.Now().Before(deadline) {
			return offline
		}
		select {
		case <-ctx.Done():
			// No try so far can have arrived.
			return fmt.Errorf("%w: %w", offline, ctx.Err())
		case <-time.After(250 * time.Millisecond):
		}
	}
}

func errOldPlane(clusterID string, cmd DispatchRunCommand) error {
	if n := needsHarnesses(cmd); n == 4 {
		return fmt.Errorf("cluster %q runs a yaaf version from before collections of documents; upgrade it", clusterID)
	} else if n == 3 {
		return fmt.Errorf("cluster %q runs a yaaf version from before tasks and checks; upgrade it", clusterID)
	} else if n > 0 {
		what := "have Git repositories and sandbox environments"
		if n == 2 {
			what = "be long-running"
		}
		return fmt.Errorf("cluster %q runs a yaaf version in which only claude-agent-sdk agents can %s; upgrade it", clusterID, what)
	}
	if len(cmd.Repositories) > 0 {
		return fmt.Errorf("cluster %q runs a yaaf version from before Git repositories; upgrade it", clusterID)
	}
	if cmd.SandboxEnvironment != nil {
		return fmt.Errorf("cluster %q runs a yaaf version from before sandbox environments; upgrade it", clusterID)
	}
	if !cmd.Agent.Runtime.LongRunning {
		return fmt.Errorf("cluster %q runs a yaaf version from before customer accounts; upgrade it to run agents for an account's users", clusterID)
	}
	return fmt.Errorf("cluster %q runs a yaaf version from before long-running agents; upgrade it", clusterID)
}

// canRun reports whether an agent plane is new enough for a command.
func canRun(s streamInfo, cmd DispatchRunCommand) bool {
	return (cmd.AccountID == "" || s.Accounts) && (!cmd.Agent.Runtime.LongRunning || s.Long) && (cmd.SandboxEnvironment == nil || s.Environments) &&
		(len(cmd.Repositories) == 0 || s.Repositories) &&
		(s.Harnesses >= needsHarnesses(cmd) || s.EnvironmentsOnHarnesses && needsHarnesses(cmd) == 1)
}

// needsHarnesses is the streamInfo.Harnesses that a command needs.
func needsHarnesses(cmd DispatchRunCommand) int {
	switch {
	case len(cmd.Agent.Tools.BuiltIn.Collections) > 0:
		return 4
	case len(cmd.Agent.Tools.BuiltIn.TaskAgents) > 0 || len(cmd.Agent.Policies.Checks) > 0:
		return 3
	case cmd.Agent.Runtime.Harness == spec.HarnessClaudeAgentSDK:
		return 0
	case cmd.Agent.Runtime.LongRunning:
		return 2
	case cmd.SandboxEnvironment != nil || len(cmd.Repositories) > 0:
		return 1
	}
	return 0
}

var (
	// lostCluster is how long a cluster may be away until its long-running runs are failed.
	lostCluster = 15 * time.Minute
	// lostPlane is how long the agent plane with a run may be away until another one of its
	// cluster, usually the same one after a restart, gets the run.
	lostPlane   = 8 * time.Second
	followEvery = 2 * time.Second
	// repeatEvery is how often a run is sent again on the same connection, in case its
	// agent plane lost it, or reported its end to an instance that no longer had the run.
	repeatEvery = time.Minute
	// ownedFor is how long this instance trusts that a run is still its own. Another takes
	// a run over only after a longer silence, for example while this one was paused.
	ownedFor = 2 * time.Second
)

// followRun looks after a long-running run while its cluster's agent plane comes and goes.
// It sends the run again on each new connection and from time to time: an agent plane that
// has the run ignores that, one that ended it says so again, and another one goes on with it. It returns when the run can't go on.
func (m *Manager) followRun(ctx context.Context, clusterID string, ar *activeRemoteRun, cmd DispatchRunCommand) error {
	sent := map[string]time.Time{} // by connection, those that existed at first included
	if !cmd.Resume {
		for _, s := range m.connections(ctx, clusterID) {
			sent[s.id] = time.Now()
		}
	}
	cmd.Resume = true
	clusterSeen, planeSeen := time.Now(), time.Now()
	tooOld := false
	t := time.NewTicker(followEvery)
	defer t.Stop()
	for {
		holder := ar.holder()
		var to announcedStream
		for _, s := range m.connections(ctx, clusterID) {
			if !canRun(s.streamInfo, cmd) {
				tooOld = true
				continue
			}
			clusterSeen, tooOld = time.Now(), false
			if s.Plane == holder {
				planeSeen = time.Now()
				to = s
				break
			}
			if s.ConnectedAt.After(to.ConnectedAt) {
				to = s
			}
		}
		if to.id != "" && (to.Plane != holder || time.Since(sent[to.id]) > repeatEvery) {
			if to.Plane == holder || holder == "" || time.Since(planeSeen) > lostPlane {
				cmd.toPlane = to.Plane
				if cmd.Said != nil {
					cmd.Earlier = cmd.Said()
				}
				if err := m.deliver(ctx, clusterID, cmd); err == nil {
					sent[to.id] = time.Now()
				} else if ctx.Err() == nil {
					log.Printf("fleet: sending run %s to cluster %s again: %v", cmd.RunID, clusterID, err)
				}
			}
		}
		if away := time.Since(clusterSeen); away > lostCluster {
			if tooOld {
				return errOldPlane(clusterID, cmd)
			}
			return fmt.Errorf("cluster %q has not been connected for %s", clusterID, away.Round(time.Minute))
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
		}
	}
}

// connections lists a cluster's connections to any instance.
func (m *Manager) connections(ctx context.Context, clusterID string) []announcedStream {
	var out []announcedStream
	m.mu.RLock()
	if rc := m.clusters[clusterID]; rc != nil && rc.stream != nil && rc.stream.open() {
		out = append(out, rc.stream.announced(clusterID))
	}
	m.mu.RUnlock()
	if _, peers := m.shared(); peers != nil {
		streams, err := m.announcedStreams(ctx, peers, clusterID)
		if err != nil {
			log.Printf("fleet: find the connections of cluster %s: %v", clusterID, err)
		}
		out = append(out, streams...)
	}
	return out
}

func (s *clusterStream) announced(clusterID string) announcedStream {
	return announcedStream{streamInfo{ConnectedAt: s.connectedAt, Accounts: s.accounts, Long: s.long, Environments: s.environments, Repositories: s.repositories, Harnesses: s.harnesses, EnvironmentsOnHarnesses: s.harnesses > 0, Plane: s.plane}, clusterID, s.id}
}

// SendMessage passes a user's message to a long-running run on a cluster. The run's
// message.user event says that it arrived.
func (m *Manager) SendMessage(ctx context.Context, clusterID, runID string, msg protocol.UserMessage) error {
	m.mu.RLock()
	ar := m.activeRuns[runID]
	m.mu.RUnlock()
	if ar == nil {
		return errors.New("the run isn't in progress here")
	}
	return m.deliver(ctx, clusterID, DispatchRunCommand{RunID: runID, Message: &msg, toPlane: ar.holder()})
}

func (m *Manager) runPending(runID, clusterID string) bool {
	return m.RunPending != nil && m.RunPending(runID, clusterID)
}

func (m *Manager) dispatchOnPeer(ctx context.Context, peers *broker.Peers, s announcedStream, cmd DispatchRunCommand) error {
	payload, err := json.Marshal(dispatchCall{ClusterID: s.cluster, StreamID: s.id, Command: cmd})
	if err != nil {
		return err
	}
	raw, err := peers.Call(ctx, s.Instance, callDispatch, payload)
	if errors.Is(err, broker.ErrPeerGone) {
		return ErrNotConnected // agent planes ignore a run they already have
	}
	if err != nil {
		return err
	}
	var ans dispatchAnswer
	if err := json.Unmarshal(raw, &ans); err != nil {
		return err
	}
	if ans.NotConnected {
		return ErrNotConnected
	}
	if ans.Error != "" {
		return errors.New(ans.Error)
	}
	return nil
}

func (m *Manager) answerDispatch(ctx context.Context, payload []byte) ([]byte, error) {
	var call dispatchCall
	if err := json.Unmarshal(payload, &call); err != nil {
		return nil, err
	}
	m.mu.RLock()
	var stream *clusterStream
	if rc := m.clusters[call.ClusterID]; rc != nil && rc.stream != nil && rc.stream.id == call.StreamID {
		stream = rc.stream
	}
	m.mu.RUnlock()
	err := ErrNotConnected
	if stream != nil {
		err = stream.send(ctx, call.Command)
	}
	ans := dispatchAnswer{NotConnected: errors.Is(err, ErrNotConnected)}
	if err != nil {
		ans.Error = err.Error()
	}
	return json.Marshal(ans)
}

/* ---- Runs ---- */

type activeRemoteRun struct {
	runInfo
	owns    func() bool // nil, or whether this instance still has the run
	onEvent func(protocol.CanonicalEvent)
	doneCh  chan error
	ctx     context.Context // ends with the run

	// handing is held while an event or the end is taken in. moved then says that another
	// instance goes on with the run, and must get what comes from now on.
	handing sync.RWMutex
	moved   bool

	mu        sync.Mutex
	ownedAt   time.Time       // when owns said so last
	plane     string          // the agent plane that a long-running run was sent to last
	seen      map[string]bool // event ids, because an agent plane may repeat a request
	approvals map[string]*sharedApproval
}

// findRun returns a run in progress and, when it belongs to this instance, the run itself.
func (m *Manager) findRun(ctx context.Context, runID string) (runInfo, *activeRemoteRun, bool, error) {
	m.mu.RLock()
	ar, ok := m.activeRuns[runID]
	peers := m.peers
	m.mu.RUnlock()
	if ok {
		return ar.runInfo, ar, true, nil
	}
	if peers == nil || runID == "" {
		return runInfo{}, nil, false, nil
	}
	found, err := peers.Announced(ctx, runList, runID)
	if err != nil {
		return runInfo{}, nil, false, err
	}
	var info runInfo
	raw, ok := found[runID]
	if !ok || json.Unmarshal([]byte(raw), &info) != nil || info.Instance == peers.ID {
		return runInfo{}, nil, false, nil
	}
	return info, nil, true, nil
}

// remoteRuns lists the runs in progress on connected clusters, on all instances.
func (m *Manager) remoteRuns(ctx context.Context) []runInfo {
	m.mu.RLock()
	out := make([]runInfo, 0, len(m.activeRuns))
	for _, ar := range m.activeRuns {
		out = append(out, ar.runInfo)
	}
	peers := m.peers
	m.mu.RUnlock()
	if peers == nil {
		return out
	}
	all, err := peers.Announced(ctx, runList)
	if err != nil {
		log.Printf("fleet: list runs: %v", err)
	}
	for _, raw := range all {
		var info runInfo
		if json.Unmarshal([]byte(raw), &info) == nil && info.Instance != peers.ID {
			out = append(out, info)
		}
	}
	return out
}

// runCall is an agent plane's request about a run. One field besides RunID is set.
type runCall struct {
	RunID    string                   `json:"runId"`
	EventID  string                   `json:"eventId,omitempty"`
	Event    *protocol.CanonicalEvent `json:"event,omitempty"`
	Done     *runDone                 `json:"done,omitempty"`
	Approval *approvalCall            `json:"approval,omitempty"`
	Plane    string                   `json:"plane,omitempty"` // the agent plane that asks
}

type runDone struct {
	Error string `json:"error,omitempty"`
	// FinalText is there when the end is reported again: this instance may not have
	// heard the run.completed event.
	FinalText string `json:"finalText,omitempty"`
}

type approvalCall struct {
	RunID    string         `json:"runId"`
	CallID   string         `json:"callId"`
	ToolName string         `json:"toolName"`
	Args     map[string]any `json:"args"`
}

type runAnswer struct {
	Ended    bool            `json:"ended,omitempty"` // the run is over
	Approval *approvalAnswer `json:"approval,omitempty"`
	// Elsewhere: another agent plane has the run now, and the one that asks must stop.
	Elsewhere bool `json:"elsewhere,omitempty"`
}

type approvalAnswer struct {
	Approved   bool           `json:"approved"`
	Reason     string         `json:"reason"`
	EditedArgs map[string]any `json:"editedArgs,omitempty"`
	// Action is the app's answer when the call is an app action.
	Action *protocol.ActionResult `json:"action,omitempty"`
	Error  string                 `json:"error,omitempty"`
}

// callRun handles a request about a run on the instance that started it. It answers w and
// returns false when that failed. The caller must have checked that the cluster has the run.
func (m *Manager) callRun(w http.ResponseWriter, r *http.Request, owner runInfo, call runCall) (runAnswer, bool) {
	m.mu.RLock()
	ar := m.activeRuns[call.RunID]
	peers := m.peers
	m.mu.RUnlock()
	var ans runAnswer
	call.Plane = r.Header.Get("X-Yaaf-Plane")
	switch {
	case ar != nil:
		ans = m.applyRunCall(r.Context(), ar, call)
	case peers == nil || owner.Instance == peers.ID:
		ans.Ended = true
	default:
		payload, err := json.Marshal(call)
		var raw []byte
		if err == nil {
			raw, err = peers.Call(r.Context(), owner.Instance, callRun, payload)
		}
		if err == nil {
			err = json.Unmarshal(raw, &ans)
		}
		if errors.Is(err, broker.ErrPeerGone) {
			ans.Ended = true
		} else if err != nil {
			if r.Context().Err() == nil {
				log.Printf("fleet: run %s: %v", call.RunID, err)
			}
			http.Error(w, "the server instance with this run can't be reached; try again", http.StatusServiceUnavailable)
			return ans, false
		}
	}
	if ans.Elsewhere {
		http.Error(w, "another agent plane has the run now", http.StatusGone)
		return ans, false
	}
	if ans.Ended && m.runPending(call.RunID, owner.ClusterID) {
		http.Error(w, "the server is restarting; try again", http.StatusServiceUnavailable)
		return ans, false
	}
	if ans.Ended {
		http.Error(w, "the run has ended", http.StatusGone)
		return ans, false
	}
	return ans, true
}

func (m *Manager) answerRunCall(ctx context.Context, payload []byte) ([]byte, error) {
	var call runCall
	if err := json.Unmarshal(payload, &call); err != nil {
		return nil, err
	}
	m.mu.RLock()
	ar := m.activeRuns[call.RunID]
	m.mu.RUnlock()
	if ar == nil {
		return json.Marshal(runAnswer{Ended: true})
	}
	return json.Marshal(m.applyRunCall(ctx, ar, call))
}

func (m *Manager) applyRunCall(ctx context.Context, ar *activeRemoteRun, call runCall) runAnswer {
	if holder := ar.holder(); holder != "" && call.Plane != "" && call.Plane != holder {
		return runAnswer{Elsewhere: true}
	}
	if call.Approval == nil {
		ar.handing.RLock()
		defer ar.handing.RUnlock()
		if ar.moved || !ar.ours(call.Done != nil) {
			return runAnswer{Ended: true}
		}
	}
	switch {
	case call.Event != nil:
		if ar.firstTime(call.EventID) && ar.onEvent != nil {
			ar.onEvent(*call.Event)
		}
	case call.Done != nil:
		var err error
		if call.Done.FinalText != "" && ar.onEvent != nil {
			ar.onEvent(protocol.CanonicalEvent{Type: protocol.EventRunCompleted, Timestamp: time.Now().UTC(), Payload: map[string]any{"finalText": call.Done.FinalText}})
		}
		if call.Done.Error != "" {
			err = errors.New(call.Done.Error)
		}
		select {
		case ar.doneCh <- err:
		default:
		}
	case call.Approval != nil:
		ans := m.awaitApproval(ctx, ar, *call.Approval)
		if errors.Is(context.Cause(ar.ctx), ErrRunMoved) && ans.Error != "" {
			return runAnswer{Ended: true} // the cluster asks again
		}
		return runAnswer{Approval: &ans}
	}
	return runAnswer{}
}

// ours reports whether the run is still this instance's. now asks for a fresh answer.
func (ar *activeRemoteRun) ours(now bool) bool {
	if ar.owns == nil {
		return true
	}
	at := time.Now().Round(0) // the wall clock, which goes on while a machine is paused
	ar.mu.Lock()
	age := at.Sub(ar.ownedAt)
	ar.mu.Unlock()
	if !now && age >= 0 && age < ownedFor {
		return true
	}
	if !ar.owns() {
		return false
	}
	ar.mu.Lock()
	ar.ownedAt = at
	ar.mu.Unlock()
	return true
}

func (ar *activeRemoteRun) holder() string {
	ar.mu.Lock()
	defer ar.mu.Unlock()
	return ar.plane
}

func (ar *activeRemoteRun) setHolder(plane string) {
	ar.mu.Lock()
	defer ar.mu.Unlock()
	ar.plane = plane
}

func (ar *activeRemoteRun) firstTime(eventID string) bool {
	if eventID == "" {
		return true // an agent plane from before events had ids
	}
	ar.mu.Lock()
	defer ar.mu.Unlock()
	if ar.seen[eventID] {
		return false
	}
	ar.seen[eventID] = true
	return true
}

// sharedApproval is an approval that requests, the first one and repeated ones, wait for.
type sharedApproval struct {
	done    chan struct{}
	answer  approvalAnswer
	cancel  context.CancelFunc
	waiters int
}

func (m *Manager) awaitApproval(ctx context.Context, ar *activeRemoteRun, req approvalCall) approvalAnswer {
	ar.mu.Lock()
	a, ok := ar.approvals[req.CallID]
	if !ok {
		actx, cancel := context.WithCancel(ar.ctx)
		a = &sharedApproval{done: make(chan struct{}), cancel: cancel}
		ar.approvals[req.CallID] = a
		go func() {
			defer cancel()
			a.answer = m.askApproval(actx, req)
			close(a.done)
		}()
	}
	a.waiters++
	ar.mu.Unlock()

	select {
	case <-a.done:
		return a.answer
	case <-ctx.Done():
	}
	giveUp := func() {
		ar.mu.Lock()
		defer ar.mu.Unlock()
		if a.waiters == 0 && ar.approvals[req.CallID] == a {
			delete(ar.approvals, req.CallID)
			a.cancel()
		}
	}
	ar.mu.Lock()
	a.waiters--
	ar.mu.Unlock()
	if _, peers := m.shared(); peers == nil {
		giveUp()
	} else {
		time.AfterFunc(approvalGrace, giveUp)
	}
	return approvalAnswer{Error: ctx.Err().Error()}
}

func (m *Manager) askApproval(ctx context.Context, req approvalCall) (ans approvalAnswer) {
	var err error
	if strings.HasPrefix(req.CallID, mcpproxy.WorkCallPrefix) {
		if m.WorkBroker == nil {
			return approvalAnswer{Error: "tasks are not available"}
		}
		res, err := m.WorkBroker.WorkTool(ctx, req.RunID, req.CallID, req.ToolName, req.Args)
		if err != nil {
			return approvalAnswer{Error: err.Error()}
		}
		return approvalAnswer{Action: &res}
	}
	if strings.HasPrefix(req.CallID, mcpproxy.ActionCallPrefix) {
		ab, ok := m.approvalBroker.(mcpproxy.ActionBroker)
		if !ok {
			return approvalAnswer{Error: "app actions are not available"}
		}
		res, err := ab.RequestAction(ctx, req.RunID, req.CallID, req.ToolName, req.Args)
		if err != nil {
			return approvalAnswer{Error: err.Error()}
		}
		return approvalAnswer{Action: &res}
	}
	// Pass a human's edited arguments through to the data plane: without this the
	// remote cluster would run the original arguments while the audit log records the
	// edited ones.
	if eb, ok := m.approvalBroker.(mcpproxy.EditedApprovalBroker); ok {
		ans.Approved, ans.Reason, ans.EditedArgs, err = eb.RequestApprovalWithEdits(ctx, req.RunID, req.CallID, req.ToolName, req.Args)
	} else {
		ans.Approved, ans.Reason, err = m.approvalBroker.RequestApproval(ctx, req.RunID, req.CallID, req.ToolName, req.Args)
	}
	if err != nil {
		ans.Error = err.Error()
	}
	return ans
}

func sortDeployments(jobs []DeploymentJob) {
	sort.Slice(jobs, func(i, j int) bool { return jobs[i].CreatedAt.After(jobs[j].CreatedAt) })
}
