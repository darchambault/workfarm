package wgstatus

import (
	"fmt"
	"regexp"
	"strings"
)

var gateName = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)

// Args tells how `workgate run` is asked for one of the dispatcher's claims:
// by a resource name, or else by flags.
func Args(resource string, shared bool) (name string, flags []string, err error) {
	if resource == "*" {
		return "", []string{"--block-all"}, nil
	}
	plain, isTag := strings.CutPrefix(resource, "tag:")
	switch {
	case !gateName.MatchString(plain):
		return "", nil, fmt.Errorf("workgate cannot hold %q", resource)
	case isTag && shared:
		return "", []string{"--tag", plain}, nil
	case isTag:
		return "", []string{"--block-tag", plain}, nil
	}
	return plain, nil, nil
}
