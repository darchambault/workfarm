//go:build !windows

package main

func cmdInstall(args []string) int {
	return fail(exitUsage, "install sets up a Windows worker; elsewhere, run workfarm-launcher from your init system (it starts `workfarm daemon` beside it)")
}
