package filesync

import (
	"crypto/rand"
	"encoding/gob"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"strings"
)

// A sandbox that keeps a thread's files on a volume needs only what changed since its last
// turn. Both sides then remember what they had when they last agreed, under an ID that the
// agent plane makes up. When the IDs differ, for example because another agent plane has the
// thread now, the sandbox gets everything and keeps what only it has.
const (
	// HeaderHave names the state that the sandbox has. Sent, even if empty, it asks the
	// agent plane to remember.
	HeaderHave = "Yaaf-Files-Have"
	// HeaderSince is in the answer if it holds only what changed since that state.
	HeaderSince = "Yaaf-Files-Since"
	// HeaderID names the state that both sides have after the transfer.
	HeaderID = "Yaaf-Files-Id"
	// HeaderNoRoom asks for only the harness's own files: the volume has no room for the
	// thread's. What both sides agreed on before stays.
	HeaderNoRoom = "Yaaf-Files-No-Room"
)

// Agreed is a state that both sides had at some moment.
type Agreed struct {
	ID    string
	State State
}

// LoadAgreed reads what SaveAgreed wrote. Without a readable file it is empty.
func LoadAgreed(file string) (a Agreed) {
	f, err := os.Open(file)
	if err != nil {
		return Agreed{}
	}
	defer f.Close()
	if gob.NewDecoder(f).Decode(&a) != nil {
		return Agreed{}
	}
	return a
}

// SaveAgreed keeps the workspace part of a state. The harness's own files aren't on the
// volume, so they are always sent.
func SaveAgreed(file string, a Agreed) error {
	kept := Agreed{ID: a.ID, State: maps.Clone(a.State)}
	maps.DeleteFunc(kept.State, func(name string, _ Stamp) bool { return !strings.HasPrefix(name, "files/") })
	f, err := os.CreateTemp(filepath.Dir(file), filepath.Base(file)+"-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	err = gob.NewEncoder(f).Encode(kept)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), file)
}

// ForgetAgreed makes the next transfer a full one.
func ForgetAgreed(file string) error {
	if err := os.Remove(file); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

func newID() string { return rand.Text() }

// SameContent reports whether two stamps are of the same version of a file, as far as size
// and time tell. A volume's change times are no help: attaching it can set them.
func (s Stamp) SameContent(o Stamp) bool {
	s.Changed, o.Changed = 0, 0
	return s.Mode == o.Mode && s.Size == o.Size && s.Mod.Equal(o.Mod)
}
