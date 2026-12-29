package dispatch

import (
	"cmp"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// The conflict rules are workgate's (its internal/queue at 032dc73): a
// resource has one exclusive holder, a tag has any number of shared ones, and
// a claim on Everything conflicts with every other job on the same machine.

// Everything is the resource a --block-all job claims.
const Everything = "*"

// TagPrefix starts the resource name of a tag, so that tag "gpu" and
// resource "gpu" never meet.
const TagPrefix = "tag:"

// FolderPrefix starts the resource name that serializes work in one source
// folder. The rest is the folder's path, which no plain name can collide with.
const FolderPrefix = "folder:"

// Claim is one resource a job needs, and how.
type Claim struct {
	Resource string `json:"resource"`
	Shared   bool   `json:"shared,omitempty"`
}

var claimName = regexp.MustCompile(`^(tag:)?[a-z0-9][a-z0-9._-]{0,63}$`)

// normalizeClaims lower-cases, checks and sorts claims.
func normalizeClaims(in []Claim) ([]Claim, error) {
	out := make([]Claim, 0, len(in))
	for _, c := range in {
		c.Resource = strings.ToLower(c.Resource)
		folder, isFolder := strings.CutPrefix(c.Resource, FolderPrefix)
		if c.Resource != Everything && !(isFolder && folder != "") && !claimName.MatchString(c.Resource) {
			return nil, fmt.Errorf("invalid resource name %q", c.Resource)
		}
		if c.Shared && !strings.HasPrefix(c.Resource, TagPrefix) {
			return nil, fmt.Errorf("%q cannot be shared: only a tag can", c.Resource)
		}
		if slices.ContainsFunc(out, func(o Claim) bool { return o.Resource == c.Resource }) {
			return nil, fmt.Errorf("%q is named twice", c.Resource)
		}
		out = append(out, c)
	}
	slices.SortFunc(out, func(a, b Claim) int { return cmp.Compare(a.Resource, b.Resource) })
	return out, nil
}

func claimsAll(cs []Claim) bool {
	return slices.ContainsFunc(cs, func(c Claim) bool { return c.Resource == Everything })
}

// conflict reports whether two jobs cannot hold their claims at once on the
// same machine.
func conflict(a, b []Claim) bool {
	if claimsAll(a) || claimsAll(b) {
		return true
	}
	for _, x := range a {
		for _, y := range b {
			if x.Resource == y.Resource && !(x.Shared && y.Shared) {
				return true
			}
		}
	}
	return false
}

// locksOn lists the resources held or wanted on one runner. jobs are in
// queue order.
func locksOn(runner string, jobs []*Job) []Lock {
	index := map[string]int{}
	var out []Lock
	for _, j := range jobs {
		holds := j.State.Held() && j.Runner == runner
		if !holds && !(j.State == Waiting && j.mayUse(runner)) {
			continue
		}
		for _, c := range j.Spec.Claims {
			i, ok := index[c.Resource]
			if !ok {
				i = len(out)
				index[c.Resource] = i
				out = append(out, Lock{Runner: runner, Resource: c.Resource, Holders: []string{}, Waiters: []string{}})
			}
			if holds {
				out[i].Holders = append(out[i].Holders, j.ID)
			} else {
				out[i].Waiters = append(out[i].Waiters, j.ID)
			}
		}
	}
	slices.SortFunc(out, func(a, b Lock) int { return cmp.Compare(a.Resource, b.Resource) })
	return out
}
