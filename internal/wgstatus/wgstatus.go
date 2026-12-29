// Package wgstatus reads how many workloads run and wait on each of this
// machine's workgate resources: from `workgate status --json`, or, with a
// workgate too old for it, from its plain status listing.
package wgstatus

import (
	"bufio"
	"bytes"
	"encoding/json"
	"os/exec"
	"regexp"
	"strings"
)

// Queue is one resource's counts.
type Queue struct {
	Running, Waiting int
}

// Read returns the counts by lower-case resource name; ok is false when
// workgate could not say.
func Read(workgate string) (map[string]Queue, bool) {
	if workgate == "" {
		return nil, false
	}
	if out, err := exec.Command(workgate, "status", "--json").Output(); err == nil {
		if q, ok := ParseJSON(out); ok {
			return q, true
		}
	}
	out, err := exec.Command(workgate, "status").Output()
	if err != nil {
		return nil, false
	}
	return ParseText(out), true
}

// ParseJSON reads `workgate status --json`.
func ParseJSON(data []byte) (map[string]Queue, bool) {
	var doc struct {
		Resources []struct {
			Resource string            `json:"resource"`
			Running  []json.RawMessage `json:"running"`
			Waiting  []json.RawMessage `json:"waiting"`
		} `json:"resources"`
	}
	if json.Unmarshal(data, &doc) != nil {
		return nil, false
	}
	out := map[string]Queue{}
	for _, r := range doc.Resources {
		out[strings.ToLower(r.Resource)] = Queue{Running: len(r.Running), Waiting: len(r.Waiting)}
	}
	return out, true
}

var entryLine = regexp.MustCompile(`^\s+[0-9a-f]{6}\s+pid\s`)

// ParseText reads the plain `workgate status` listing: RESOURCE: headers,
// RUNNING and WAITING sections, one entry line per workload.
func ParseText(data []byte) map[string]Queue {
	out := map[string]Queue{}
	res, section := "", ""
	sc := bufio.NewScanner(bytes.NewReader(data))
	for sc.Scan() {
		line := strings.TrimRight(sc.Text(), "\r")
		switch {
		case strings.HasPrefix(line, "RESOURCE:"):
			res, section = strings.ToLower(strings.TrimSpace(strings.TrimPrefix(line, "RESOURCE:"))), ""
		case line == "RUNNING" || line == "WAITING":
			section = line
		case res != "" && entryLine.MatchString(line):
			q := out[res]
			if section == "RUNNING" {
				q.Running++
			} else if section == "WAITING" {
				q.Waiting++
			}
			out[res] = q
		}
	}
	return out
}
