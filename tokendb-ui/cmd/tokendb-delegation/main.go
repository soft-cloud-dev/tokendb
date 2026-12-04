package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"tokendb-ui/delegation"
)

func usage() {
	fmt.Fprintf(os.Stderr, `usage: tokendb delegation <subcommand> [options]

Subcommands:
  build   --domains-dir DIR --output DB [options]   Build & verify delegations.db
  verify  <db_path>                                 Verify delegations.db integrity
  lookup  [--db PATH] [--max-zone-age 48h] <handle...>
                                                    Look up delegated zones locally
`)
	os.Exit(2)
}

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	sub := os.Args[1]
	args := os.Args[2:]

	switch sub {
	case "build":
		os.Exit(cmdBuild(args))
	case "verify":
		os.Exit(cmdVerify(args))
	case "lookup":
		os.Exit(cmdLookup(args))
	case "-h", "--help", "help":
		usage()
	default:
		fmt.Fprintf(os.Stderr, "error: unknown subcommand %q\n", sub)
		usage()
	}
}

func cmdBuild(args []string) int {
	fs := flag.NewFlagSet("build", flag.ExitOnError)
	domainsDir := fs.String("domains-dir", "domains", "directory containing <zone>.txt.zst domainsets")
	outputPath := fs.String("output", "delegations.db", "output SQLite database path")
	snapshotDate := fs.String("snapshot-date", "", "snapshot UTC date YYYY-MM-DD")
	zonesConfig := fs.String("zones-config", defaultZonesConfig(), "path to config/zones.txt")
	manifestPath := fs.String("manifest", "", "optional path to domainsets manifest.json")
	jsonOut := fs.Bool("json", false, "emit JSON build report")
	_ = fs.Parse(args)

	rep, err := delegation.BuildIndex(delegation.BuildConfig{
		DomainsDir:      *domainsDir,
		OutputPath:      *outputPath,
		SnapshotDate:    *snapshotDate,
		ZonesConfigPath: *zonesConfig,
		ManifestPath:    *manifestPath,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return 1
	}
	if *jsonOut {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(rep)
		return 0
	}
	fmt.Printf("Built %s (%d unique handles, %d delegations across %d/%d zones)\n",
		rep.OutputPath, rep.TotalHandles, rep.TotalDelegations, rep.IndexedZones, rep.ExpectedZones)
	return 0
}

func cmdVerify(args []string) int {
	fs := flag.NewFlagSet("verify", flag.ExitOnError)
	jsonOut := fs.Bool("json", false, "emit JSON report")
	_ = fs.Parse(args)
	if fs.NArg() != 1 {
		fmt.Fprintln(os.Stderr, "usage: tokendb delegation verify <db_path>")
		return 2
	}
	rep, err := delegation.VerifyIndexFile(fs.Arg(0))
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return 1
	}
	if *jsonOut {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(rep)
		return 0
	}
	fmt.Printf("Verified %s (%d handles, %d delegations, %d/%d zones)\n",
		rep.OutputPath, rep.TotalHandles, rep.TotalDelegations, rep.IndexedZones, rep.ExpectedZones)
	return 0
}

func cmdLookup(args []string) int {
	fs := flag.NewFlagSet("lookup", flag.ExitOnError)
	dbPath := fs.String("db", envOrDefault("TOKENDB_DELEGATIONS_DB", "delegations.db"), "path to delegations.db")
	zonesConfig := fs.String("zones-config", defaultZonesConfig(), "path to config/zones.txt")
	maxAge := fs.Duration("max-zone-age", delegation.DefaultMaxZoneAge, "maximum zone snapshot age")
	jsonOut := fs.Bool("json", false, "emit JSON output")
	_ = fs.Parse(args)

	if fs.NArg() < 1 {
		fmt.Fprintln(os.Stderr, "usage: tokendb delegation lookup [--db PATH] <handle ...>")
		return 2
	}

	expZones := loadZonesList(*zonesConfig)
	st, err := delegation.OpenStore(*dbPath, delegation.StoreOptions{
		ExpectedZones: expZones,
		MaxZoneAge:    *maxAge,
		AllowMissing:  false,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return 1
	}
	defer st.Close()

	handles := fs.Args()
	resMap := st.InspectBatch(handles, time.Now().UTC())
	if *jsonOut {
		ordered := make([]delegation.DelegationResult, 0, len(handles))
		for _, h := range handles {
			ordered = append(ordered, resMap[h])
		}
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(ordered)
		return 0
	}
	for _, h := range handles {
		r := resMap[h]
		zones := r.DisplayLabel
		if len(r.DelegatedZones) > 0 {
			zones = strings.Join(r.DelegatedZones, ", ")
		}
		fmt.Printf("%s\t%s\t%s\n", r.Query, r.Status, zones)
	}
	return 0
}

func defaultZonesConfig() string {
	for _, p := range []string{"config/zones.txt", filepath.Join("..", "config", "zones.txt")} {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return ""
}

func loadZonesList(path string) []string {
	if path == "" {
		return nil
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var out []string
	for _, line := range strings.Split(string(b), "\n") {
		z := strings.TrimSpace(line)
		if z != "" && !strings.HasPrefix(z, "#") {
			out = append(out, z)
		}
	}
	return out
}

func envOrDefault(k, def string) string {
	if v := strings.TrimSpace(os.Getenv(k)); v != "" {
		return v
	}
	return def
}
