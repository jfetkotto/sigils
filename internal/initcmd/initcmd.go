// Package initcmd implements "sigils init": it writes a .sigils.yaml for a
// workspace with a placeholder for the filelist (or the filelists named on the
// command line), so the file is a starting point to edit rather than something
// to write from the docs.
package initcmd

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/jfetkotto/sigils/internal/workspace"
)

// file is the layout of the generated .sigils.yaml: every field
// workspace.Config reads.
type file struct {
	Filelists []string `yaml:"filelists"`
}

// PlaceholderFilelist stands in for the filelist until the user names theirs.
const PlaceholderFilelist = "path/to/filelist.f"

// Run is "sigils init [flags] [dir]". It returns the process exit status.
func Run(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("sigils init", flag.ContinueOnError)
	fs.SetOutput(stderr)
	force := fs.Bool("force", false, "overwrite an existing "+workspace.ConfigFileName)
	var lists multi
	fs.Var(&lists, "filelist", "a top-level filelist, relative to the directory (repeatable; default: a placeholder)")
	printOnly := fs.Bool("print", false, "print the file instead of writing it")
	fs.Usage = func() {
		fmt.Fprintf(stderr, "usage: sigils init [-force] [-print] [-filelist path]... [dir]\n\n"+
			"Writes %s in dir (default: the current directory) with a placeholder\n"+
			"for the filelist to replace.\n\n", workspace.ConfigFileName)
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	dir := "."
	if fs.NArg() > 1 {
		fs.Usage()
		return 2
	}
	if fs.NArg() == 1 {
		dir = fs.Arg(0)
	}
	info, err := os.Stat(dir)
	if err != nil || !info.IsDir() {
		fmt.Fprintf(stderr, "sigils init: %s is not a directory\n", dir)
		return 2
	}

	filelists := []string(lists)
	placeholder := len(filelists) == 0
	if placeholder {
		filelists = []string{PlaceholderFilelist}
	}
	data, err := Render(filelists)
	if err != nil {
		fmt.Fprintf(stderr, "sigils init: %v\n", err)
		return 1
	}
	if *printOnly {
		stdout.Write(data)
		return 0
	}
	path := filepath.Join(dir, workspace.ConfigFileName)
	if _, err := os.Stat(path); err == nil && !*force {
		fmt.Fprintf(stderr, "sigils init: %s already exists (use -force to overwrite it)\n", path)
		return 1
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		fmt.Fprintf(stderr, "sigils init: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "wrote %s\n", path)
	if placeholder {
		fmt.Fprintf(stdout, "replace %q under \"filelists\" with your top-level filelist so the server indexes your sources\n", PlaceholderFilelist)
	} else {
		fmt.Fprintf(stdout, "filelists: %s\n", strings.Join(filelists, ", "))
	}
	return 0
}

type multi []string

func (m *multi) String() string     { return strings.Join(*m, ",") }
func (m *multi) Set(s string) error { *m = append(*m, filepath.ToSlash(s)); return nil }

// Render returns the file's text for the given top-level filelists.
func Render(filelists []string) ([]byte, error) {
	f := file{Filelists: append([]string{}, filelists...)}
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(f); err != nil {
		return nil, err
	}
	if err := enc.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
