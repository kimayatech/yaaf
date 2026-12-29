package enterprise

import (
	"encoding/json"
	"errors"
	"strings"
	"time"
)

// Someone who signs in for the first time and has been invited chooses, before they get
// an account, between joining and an organization of their own. Anyone can invite any
// address, so an invitation isn't accepted for them; and an organization made anyway
// would be left empty when they join.

// ErrChooseInvitation is returned for a first sign-in that needs that choice.
var ErrChooseInvitation = errors.New("choose whether to join the organization that invited you")

// JoinNone is the SSOIdentity.Join of someone who wants an organization of their own.
const JoinNone = "none"

// StateJoining holds identities that signed in and haven't chosen yet, by a token that
// only their browser has.
const StateJoining = "joining"

// JoiningTTL is how long someone has to choose.
const JoiningTTL = 15 * time.Minute

// Joining is a verified first sign-in that waits for the choice.
type Joining struct {
	Identity  SSOIdentity `json:"identity"`
	ReturnTo  string      `json:"returnTo"`
	ExpiresAt time.Time   `json:"expiresAt"`
}

func (g *Governance) joiningStore() Persistence {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.persist != nil {
		return g.persist
	}
	if g.joining == nil {
		g.joining = NewMemoryPersistence()
	}
	return g.joining
}

// SaveJoining keeps a sign-in until its person chooses, and drops those nobody came back to.
func (g *Governance) SaveJoining(id SSOIdentity, returnTo string) (token string, err error) {
	store := g.joiningStore()
	now := time.Now().UTC()
	all, err := store.ListState(StateJoining)
	if err != nil {
		return "", err
	}
	for k, raw := range all {
		var j Joining
		if json.Unmarshal(raw, &j) != nil || now.After(j.ExpiresAt) {
			_ = store.DeleteState(StateJoining, k)
		}
	}
	raw, err := json.Marshal(Joining{Identity: id, ReturnTo: returnTo, ExpiresAt: now.Add(JoiningTTL)})
	if err != nil {
		return "", err
	}
	token = randomToken(32)
	return token, store.SaveState(StateJoining, token, raw)
}

// JoiningByToken returns the sign-in that waits under token.
func (g *Governance) JoiningByToken(token string) (Joining, bool, error) {
	if token == "" {
		return Joining{}, false, nil
	}
	raw, ok, err := g.joiningStore().GetState(StateJoining, token)
	if err != nil || !ok {
		return Joining{}, false, err
	}
	var j Joining
	if err := json.Unmarshal(raw, &j); err != nil {
		return Joining{}, false, err
	}
	return j, time.Now().Before(j.ExpiresAt), nil
}

// DropJoining forgets a sign-in once it has gone on.
func (g *Governance) DropJoining(token string) error {
	return g.joiningStore().DeleteState(StateJoining, token)
}

// InvitationsFor returns what an address that isn't signed in yet can join, oldest first.
func (g *Governance) InvitationsFor(email string) []Invitation {
	email = strings.ToLower(strings.TrimSpace(email))
	_ = g.reloadState(true)
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.invitationsLocked(g.outsideOrgLocked(g.membershipsLocked(email), g.enforcedOrgLocked(email)))
}

// chosenInvitation finds the invitation a first sign-in joins: nil for none, or
// ErrChooseInvitation while the person hasn't said.
func chosenInvitation(memberships []*Member, join string) (*Member, error) {
	waiting := false
	for _, m := range memberships {
		if m.Status != "invited" {
			continue
		}
		if m.ID == join {
			return m, nil
		}
		waiting = true
	}
	switch {
	case join == JoinNone || (join == "" && !waiting):
		return nil, nil
	case join == "":
		return nil, ErrChooseInvitation
	}
	return nil, ErrNotFound // withdrawn meanwhile
}
