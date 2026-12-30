// Command grafana-sidecar provisions Grafana from ConfigMaps and Secrets.
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"runtime/debug"
)

// version is set by the linker.
var version = "dev"

func main() {
	err := run(os.Args[1:], os.Stdout)

	if err != nil && !errors.Is(err, flag.ErrHelp) {
		fmt.Fprintln(os.Stderr, "grafana-sidecar:", err)
		os.Exit(1)
	}
}

func run(args []string, out io.Writer) error {
	flags := flag.NewFlagSet("grafana-sidecar", flag.ContinueOnError)
	showVersion := flags.Bool("version", false, "Print the version and exit.")

	if err := flags.Parse(args); err != nil {
		return err
	}

	if flags.NArg() > 0 {
		return fmt.Errorf("unexpected argument %q", flags.Arg(0))
	}

	if *showVersion {
		_, err := fmt.Fprintln(out, versionString())
		return err
	}

	return errors.New("nothing to do yet")
}

func versionString() string {
	if info, ok := debug.ReadBuildInfo(); ok && version == "dev" {
		for _, s := range info.Settings {
			if s.Key == "vcs.revision" {
				return version + "-" + s.Value
			}
		}
	}

	return version
}
