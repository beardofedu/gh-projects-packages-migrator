// Package cli implements the gh extension command line.
package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"

	"github.com/beardofedu/gh-projects-packages-migrator/internal/github"
	"github.com/beardofedu/gh-projects-packages-migrator/internal/packages"
	"github.com/beardofedu/gh-projects-packages-migrator/internal/projects"
)

const help = `gh projects-packages-migrator - copy Projects v2 and GitHub Packages

Usage:
  gh projects-packages-migrator projects export [flags]
  gh projects-packages-migrator projects import [flags]
  gh projects-packages-migrator projects migrate [flags]
  gh projects-packages-migrator packages migrate [flags]

Run any command with --help for its flags. Imports and migrations are dry runs
unless --apply is supplied. Sources are never deleted.

Tokens: GH_SOURCE_TOKEN and GH_TARGET_TOKEN, or gh auth token for each host.
Use --source-token-env / --target-token-env to choose other environment names.
`

type endpointFlags struct {
	host, apiURL, owner, tokenEnv string
}

func endpoint(fs *flag.FlagSet, prefix string) *endpointFlags {
	e := &endpointFlags{}
	fs.StringVar(&e.host, prefix+"-host", "github.com", prefix+" GitHub hostname (github.com, enterprise.ghe.com, or GHES)")
	fs.StringVar(&e.apiURL, prefix+"-api-url", "", prefix+" REST API root override (GraphQL URL derived automatically)")
	fs.StringVar(&e.owner, prefix+"-owner", "", prefix+" organization or user login")
	fs.StringVar(&e.tokenEnv, prefix+"-token-env", "GH_"+strings.ToUpper(prefix)+"_TOKEN", "environment variable holding the "+prefix+" token")
	return e
}

func (e endpointFlags) client(ctx context.Context) (*github.Client, string, error) {
	if e.owner == "" || strings.ContainsAny(e.owner, "/\\?# \t\r\n") {
		return nil, "", fmt.Errorf("a valid owner login is required")
	}
	rest, graphql, err := github.APIURLs(e.host, e.apiURL)
	if err != nil {
		return nil, "", err
	}
	token := os.Getenv(e.tokenEnv)
	if token == "" {
		cmd := exec.CommandContext(ctx, "gh", "auth", "token", "--hostname", e.host)
		data, err := cmd.Output()
		if err != nil {
			return nil, "", fmt.Errorf("set %s or sign in with gh auth login --hostname %s", e.tokenEnv, e.host)
		}
		token = strings.TrimSpace(string(data))
	}
	if token == "" {
		return nil, "", fmt.Errorf("%s is empty and gh returned no token", e.tokenEnv)
	}
	return github.New(graphql, token), rest, nil
}

func Run(ctx context.Context, args []string, out, errOut io.Writer) error {
	if len(args) == 0 || (len(args) == 1 && (args[0] == "--help" || args[0] == "-h" || args[0] == "help")) {
		_, err := io.WriteString(out, help)
		return err
	}
	if len(args) < 2 {
		return fmt.Errorf("expected a command; run with --help")
	}
	group, command := args[0], args[1]
	switch group + " " + command {
	case "projects export", "projects import", "projects migrate", "packages migrate":
	default:
		return fmt.Errorf("unknown command %q; run with --help", group+" "+command)
	}
	fs := flag.NewFlagSet(group+" "+command, flag.ContinueOnError)
	fs.SetOutput(errOut)
	var source, target *endpointFlags
	if command != "import" {
		source = endpoint(fs, "source")
	}
	if command != "export" {
		target = endpoint(fs, "target")
	}
	var apply, allowLossy bool
	if command != "export" {
		fs.BoolVar(&apply, "apply", false, "perform writes (default is a read-only preflight/dry run)")
	}
	var sourceKind, targetKind, output, input, mapping string
	var number int
	var types, names, sourceRegistry, targetRegistry, sourceUsername, targetUsername string
	var allowIncomplete bool
	if group == "projects" {
		if source != nil {
			fs.StringVar(&sourceKind, "source-owner-type", "organization", "organization or user")
			fs.IntVar(&number, "project", 0, "source project number")
		}
		if target != nil {
			fs.StringVar(&targetKind, "target-owner-type", "organization", "organization or user")
			fs.StringVar(&mapping, "mapping", "", "JSON file with explicit items and users mappings")
			fs.BoolVar(&allowLossy, "allow-lossy", false, "acknowledge listed unsupported fields/redacted items")
		}
		if command == "export" {
			fs.StringVar(&output, "output", "", "new private JSON archive file (will not overwrite)")
		}
		if command == "import" {
			fs.StringVar(&input, "input", "", "project JSON archive to import")
		}
	} else {
		fs.StringVar(&types, "types", "container,npm,maven,nuget,rubygems", "comma-separated package types")
		fs.StringVar(&names, "names", "", "comma-separated exact package names (default: all)")
		fs.StringVar(&sourceRegistry, "source-registry", "", "source registry URL override; see README for ecosystem-specific form")
		fs.StringVar(&targetRegistry, "target-registry", "", "target registry URL override; see README for ecosystem-specific form")
		fs.StringVar(&sourceUsername, "source-username", "", "token owner's login for registry authentication (default: authenticated GET /user)")
		fs.StringVar(&targetUsername, "target-username", "", "token owner's login for registry authentication (default: authenticated GET /user)")
		fs.BoolVar(&allowIncomplete, "allow-incomplete", false, "acknowledge Maven classifiers / NuGet symbols and listing-state limitations")
	}
	if err := fs.Parse(args[2:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if fs.NArg() != 0 {
		return fmt.Errorf("unexpected positional arguments: %q; flags must follow the command", fs.Args())
	}
	if group == "packages" {
		sc, sourceAPI, err := source.client(ctx)
		if err != nil {
			return fmt.Errorf("source: %w", err)
		}
		tc, targetAPI, err := target.client(ctx)
		if err != nil {
			return fmt.Errorf("target: %w", err)
		}
		return packages.Run(ctx, packages.Config{
			Source: packages.Endpoint{APIURL: sourceAPI, RegistryURL: sourceRegistry, Owner: source.owner, Token: sc.Token, Username: sourceUsername},
			Target: packages.Endpoint{APIURL: targetAPI, RegistryURL: targetRegistry, Owner: target.owner, Token: tc.Token, Username: targetUsername},
			Types:  split(types), Names: split(names), Apply: apply, AllowIncomplete: allowIncomplete,
		}, out)
	}
	var a projects.Archive
	if command == "import" {
		if input == "" {
			return fmt.Errorf("--input is required")
		}
		f, err := os.Open(input)
		if err != nil {
			return err
		}
		a, err = projects.Read(io.LimitReader(f, 256<<20))
		f.Close()
		if err != nil {
			return err
		}
	} else {
		if command == "export" && output == "" {
			return fmt.Errorf("--output is required")
		}
		if number < 1 {
			return fmt.Errorf("--project must be a positive project number")
		}
		sc, _, err := source.client(ctx)
		if err != nil {
			return fmt.Errorf("source: %w", err)
		}
		a, err = projects.Export(ctx, sc, source.owner, sourceKind, number)
		if err != nil {
			return err
		}
	}
	if command == "export" {
		if err := writeArchive(output, a); err != nil {
			return err
		}
		fmt.Fprintf(out, "Exported %q: %d fields, %d items to %s\n", a.Project.Title, len(a.Project.Fields), len(a.Project.Items), output)
		for _, warning := range a.Warnings {
			fmt.Fprintln(out, "WARNING:", warning)
		}
		return nil
	}
	var m projects.Mapping
	if mapping != "" {
		f, err := os.Open(mapping)
		if err != nil {
			return err
		}
		m, err = projects.ReadMapping(io.LimitReader(f, 16<<20))
		f.Close()
		if err != nil {
			return err
		}
	}
	tc, _, err := target.client(ctx)
	if err != nil {
		return fmt.Errorf("target: %w", err)
	}
	return projects.Import(ctx, tc, a, projects.ImportConfig{Owner: target.owner, OwnerType: targetKind, Mapping: m, Apply: apply, AllowLossy: allowLossy}, out)
}

func split(s string) []string {
	var values []string
	for _, v := range strings.Split(s, ",") {
		if v = strings.TrimSpace(v); v != "" {
			values = append(values, v)
		}
	}
	return values
}

func writeArchive(path string, a projects.Archive) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	enc := json.NewEncoder(f)
	enc.SetIndent("", "  ")
	writeErr := enc.Encode(a)
	closeErr := f.Close()
	if writeErr != nil || closeErr != nil {
		return fmt.Errorf("archive write failed (inspect incomplete file %q): %w", path, errors.Join(writeErr, closeErr))
	}
	return nil
}
