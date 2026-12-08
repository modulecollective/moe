package cli

import "io"

func init() {
	Register(&Command{CLIOnly: true,
		Name:    "where",
		Summary: "print resolved bureaucracy path",
		Run:     runWhere,
	})
}

func runWhere(args []string, stdout, stderr io.Writer) int {
	path, err := findRoot(stderr)
	if err != nil {
		return 1
	}
	moePrintln(stdout, path)
	return 0
}
