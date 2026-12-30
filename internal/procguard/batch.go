package procguard

import "strings"

// batchLine is the command line that makes cmd.exe run a batch file with
// arguments. Windows' own way of starting one loses the quotes around the
// file's path when an argument is quoted too.
func batchLine(comspec, file string, args []string) string {
	parts := []string{`"` + file + `"`}
	for _, a := range args {
		if a == "" || strings.ContainsAny(a, " \t\"&|<>()^,;=!'`") {
			a = `"` + strings.ReplaceAll(a, `"`, `""`) + `"`
		}
		parts = append(parts, a)
	}
	return `"` + comspec + `" /d /s /c "` + strings.Join(parts, " ") + `"`
}

func isBatch(file string) bool {
	f := strings.ToLower(file)
	return strings.HasSuffix(f, ".cmd") || strings.HasSuffix(f, ".bat")
}
