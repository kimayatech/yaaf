package gitproxy

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/kimayatech/yaaf/spec"
)

// push is the begin of a request to git-receive-pack: a list of what it changes, before the
// objects. See gitprotocol-pack and gitprotocol-http in Git's documentation.
type push struct {
	read    []byte // of the request
	updates []update
	caps    []string
	options bool // it comes with push options
}

type update struct{ from, to, ref string }

// maxList is how long the list of changes can be.
const maxList = 1 << 20

// pushCaps are the ways to push that this proxy understands. A Git server reads them less
// strictly than one would think, so everything else is refused.
var (
	pushCaps       = []string{"report-status", "report-status-v2", "side-band-64k", "quiet", "atomic", "ofs-delta", "delete-refs"}
	pushCapsValued = []string{"object-format", "agent", "session-id"} // as name=value
)

var objectID = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)

func readPush(body io.Reader) (*push, error) {
	p := &push{}
	in := io.TeeReader(body, (*appender)(&p.read))
	for {
		line, flush, err := readPacket(in)
		if err != nil {
			return nil, fmt.Errorf("read the push: %w", err)
		}
		if len(p.read) > maxList {
			return nil, errors.New("the push changes too many branches")
		}
		if flush {
			// None at all when Git only tries whether it may send a request. Without a report,
			// nobody would hear of what was pushed.
			if len(p.updates) > 0 && !slices.Contains(p.caps, "report-status") && !slices.Contains(p.caps, "report-status-v2") {
				return nil, errors.New("a push has to ask for a report")
			}
			return p, nil
		}
		text := strings.TrimSuffix(string(line), "\n")
		if len(p.updates) == 0 {
			if id, ok := strings.CutPrefix(text, "shallow "); ok && objectID.MatchString(id) {
				continue
			}
			var caps string
			text, caps, _ = strings.Cut(text, "\x00")
			if strings.ContainsFunc(caps, unicode.IsControl) {
				return nil, errors.New("the push has a list of branches that yaaf can't read")
			}
			p.caps = strings.Split(strings.TrimSpace(caps), " ")
			for _, c := range p.caps {
				name, _, valued := strings.Cut(c, "=")
				if name == "push-options" {
					// They come after the list, and are commands to some hosts: GitLab merges with them.
					p.options = true
				} else if c != "" && !(slices.Contains(pushCaps, c) || valued && slices.Contains(pushCapsValued, name)) {
					return nil, fmt.Errorf("a push can't use %q through yaaf", c)
				}
			}
			if text == "push-cert" {
				return nil, errors.New("signed pushes don't work through yaaf. Push without --signed")
			}
		}
		from, rest, _ := strings.Cut(text, " ")
		to, ref, _ := strings.Cut(rest, " ")
		if !objectID.MatchString(from) || !objectID.MatchString(to) || !strings.HasPrefix(ref, "refs/") || strings.ContainsAny(ref, " \x00\n") {
			return nil, errors.New("the push has a list of branches that yaaf can't read")
		}
		p.updates = append(p.updates, update{from, to, ref})
	}
}

type appender []byte

func (a *appender) Write(p []byte) (int, error) { *a = append(*a, p...); return len(p), nil }

// readPacket reads one of the packets that Git's requests consist of. Those without content
// that aren't the end of a list don't occur here.
func readPacket(r io.Reader) (data []byte, flush bool, err error) {
	var head [4]byte
	if _, err := io.ReadFull(r, head[:]); err != nil {
		return nil, false, err
	}
	n, err := strconv.ParseUint(string(head[:]), 16, 16)
	switch {
	case err != nil, n > 0 && n < 4:
		return nil, false, errors.New("it isn't in Git's format")
	case n == 0:
		return nil, true, nil
	}
	data = make([]byte, n-4)
	_, err = io.ReadFull(r, data)
	return data, false, err
}

func packet(data string) string { return fmt.Sprintf("%04x%s", len(data)+4, data) }

// refusedBy lists what the agent may not change, by the names that people use.
func (p *push) refusedBy(repo spec.Repository) (refused []string) {
	for _, u := range p.updates {
		branch, ok := strings.CutPrefix(u.ref, "refs/heads/")
		if !ok {
			if tag, isTag := strings.CutPrefix(u.ref, "refs/tags/"); isTag {
				refused = append(refused, "the tag "+tag)
			} else {
				refused = append(refused, u.ref)
			}
		} else if !repo.MayPush(branch) {
			refused = append(refused, branch)
		}
	}
	return refused
}

// answer refuses all of a push in the way of a Git server, so that Git shows the reason for
// each branch.
func (p *push) answer(w http.ResponseWriter, reason string) {
	w.Header().Set("Content-Type", "application/x-git-receive-pack-result")
	w.Header().Set("Cache-Control", "no-cache")
	var b strings.Builder
	b.WriteString(packet("unpack ok\n"))
	for _, u := range p.updates {
		b.WriteString(packet("ng " + u.ref + " " + reason + "\n"))
	}
	b.WriteString("0000")
	report := b.String()
	if !slices.Contains(p.caps, "side-band-64k") {
		_, _ = io.WriteString(w, report)
		return
	}
	for len(report) > 0 {
		n := min(len(report), 60_000)
		_, _ = io.WriteString(w, packet("\x01"+report[:n]))
		report = report[n:]
	}
	_, _ = io.WriteString(w, "0000")
}

// report collects what a Git server says about a push from its answer.
type report struct {
	bands bool // it comes in packets of its own, among messages for people
	in    []byte
	out   []byte
}

func (r *report) Write(p []byte) (int, error) {
	if !r.bands {
		r.keep(p)
		return len(p), nil
	}
	r.in = append(r.in, p...)
	for len(r.in) >= 4 {
		n, err := strconv.ParseUint(string(r.in[:4]), 16, 16)
		if err != nil {
			r.in = nil
			break
		}
		size := int(max(n, 4))
		if len(r.in) < size {
			break
		}
		if data := r.in[4:size]; len(data) > 0 && data[0] == 1 {
			r.keep(data[1:])
		}
		r.in = r.in[size:]
	}
	return len(p), nil
}

func (r *report) keep(p []byte) {
	if len(r.out)+len(p) <= maxList {
		r.out = append(r.out, p...)
	}
}

// accepted are the branches that the server says it changed.
func (p *push) accepted(rep *report) (done []Update) {
	ok := map[string]bool{}
	for in := bytes.NewReader(rep.out); ; {
		line, flush, err := readPacket(in)
		if err != nil || flush {
			break
		}
		if ref, found := strings.CutPrefix(strings.TrimSuffix(string(line), "\n"), "ok "); found {
			ok[ref] = true
		}
	}
	for _, u := range p.updates {
		if !ok[u.ref] {
			continue
		}
		d := Update{Branch: strings.TrimPrefix(u.ref, "refs/heads/"), Commit: u.to, Created: strings.Trim(u.from, "0") == ""}
		if strings.Trim(u.to, "0") == "" {
			d.Commit = ""
		}
		done = append(done, d)
	}
	return done
}
