package main

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/darchambault/workfarm/internal/execjob"
	"github.com/darchambault/workfarm/internal/trust"
	"github.com/darchambault/workfarm/internal/wfpb"
)

func cmdPrune(args []string) int {
	fs := newFlags("prune")
	host := fs.String("host", "", "only this worker (default: every paired worker)")
	days := fs.Int("days", 30, "remove copies unused for at least this many days")
	yes := fs.Bool("yes", false, "remove without asking")
	if pos, err := parseInterleaved(fs, args); err != nil || len(pos) != 0 || *days < 1 {
		return fail(exitUsage, "prune [--host <name>] [--days <n>] [--yes]")
	}
	c, code := newController()
	if c == nil {
		return code
	}
	var hosts []trust.Host
	if *host != "" {
		h, err := c.Hosts.Find(*host)
		if err != nil {
			return fail(exitUsage, "%v", err)
		}
		hosts = []trust.Host{h}
	} else {
		var err error
		if hosts, err = c.Hosts.List(); err != nil {
			return fail(1, "%v", err)
		}
	}
	ctx := context.Background()
	in := bufio.NewReader(os.Stdin)
	rc := 0
	for _, h := range hosts {
		list, err := c.Prune(ctx, h, *days, nil)
		if err != nil {
			fmt.Fprintf(os.Stderr, "workfarm: %s: %v\n", h.Name, err)
			rc = 1
			continue
		}
		if len(list.Copies) == 0 {
			fmt.Printf("%s: no working copy unused for %d days.\n", h.Name, *days)
			continue
		}
		var total uint64
		var slugs []string
		fmt.Printf("%s: working copies unused for %d days or more:\n", h.Name, *days)
		for _, w := range list.Copies {
			printCopy(w)
			total += w.SizeBytes
			slugs = append(slugs, w.Slug)
		}
		if !*yes {
			fmt.Printf("Remove these %d from %s, %s? A removed copy is rebuilt from scratch on its next run (for Unity, a full import). [y/N] ",
				len(slugs), h.Name, execjob.Bytes(int64(total)))
			line, _ := in.ReadString('\n')
			if a := strings.ToLower(strings.TrimSpace(line)); a != "y" && a != "yes" {
				fmt.Println("Kept them.")
				continue
			}
		}
		res, err := c.Prune(ctx, h, *days, slugs)
		if err != nil {
			fmt.Fprintf(os.Stderr, "workfarm: %s: %v\n", h.Name, err)
			rc = 1
			continue
		}
		for _, w := range res.Copies {
			if w.Removed {
				fmt.Printf("  removed %s, %s\n", w.Slug, execjob.Bytes(int64(w.SizeBytes)))
			} else {
				fmt.Printf("  kept %s: %s\n", w.Slug, w.KeptBecause)
				rc = 1
			}
		}
	}
	return rc
}

func printCopy(w *wfpb.WorkCopyInfo) {
	src := w.SourcePath
	if src == "" {
		src = "(source unknown)"
	}
	used := "never"
	if w.LastUsedUnix > 0 {
		used = time.Unix(w.LastUsedUnix, 0).Format("2006-01-02")
	}
	fmt.Printf("  %s  %s  last used %s  %s\n", w.Slug, src, used, execjob.Bytes(int64(w.SizeBytes)))
}
