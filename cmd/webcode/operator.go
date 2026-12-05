package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"webcode/internal/deploy"
	"webcode/internal/pki"
	"webcode/internal/selftest"
)

func runPKI(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: webcode pki init|request|issue|inspect; all paths must be absolute")
	}
	mode := args[0]
	f := flag.NewFlagSet("pki "+mode, flag.ContinueOnError)
	var out, ca, csr, file, role, name, hosts string
	var days int
	switch mode {
	case "init":
		f.StringVar(&out, "out", "", "new private CA directory (never overwritten)")
		f.IntVar(&days, "days", 365, "CA validity, 30-3650 days")
	case "request", "issue":
		f.StringVar(&out, "out", "", "new output directory (never overwritten)")
		f.StringVar(&role, "role", "", "explicit node or gateway identity")
		f.StringVar(&name, "name", "", "explicit lowercase node/gateway name")
		f.StringVar(&hosts, "hosts", "", "comma-separated exact node DNS/IP SANs; omit for gateway")
		if mode == "issue" {
			f.StringVar(&ca, "ca", "", "private CA directory")
			f.StringVar(&csr, "csr", "", "requester's public CSR file")
			f.IntVar(&days, "days", 30, "leaf validity, 1-90 days")
		}
	case "inspect":
		f.StringVar(&file, "file", "", "certificate or CSR; private keys are never printed")
	default:
		return errors.New("unknown pki action")
	}
	if err := f.Parse(args[1:]); err != nil {
		return err
	}
	if f.NArg() != 0 {
		return errors.New("unexpected pki arguments")
	}
	id := pki.Identity{Role: role, Name: name}
	if hosts != "" {
		id.Hosts = strings.Split(hosts, ",")
	}
	var info pki.Info
	var err error
	switch mode {
	case "init":
		info, err = pki.Init(out, days)
	case "request":
		info, err = pki.Request(out, id)
	case "issue":
		info, err = pki.Issue(ca, csr, out, id, days)
	case "inspect":
		info, err = pki.Inspect(file)
	}
	if err != nil {
		return err
	}
	return json.NewEncoder(os.Stdout).Encode(info)
}
func runSelftest(args []string) error {
	f := flag.NewFlagSet("selftest", flag.ContinueOnError)
	out := f.String("out", "", "NEW absolute directory for isolated state, temporary test keys, logs and report.json")
	if err := f.Parse(args); err != nil {
		return err
	}
	if f.NArg() != 0 {
		return errors.New("unexpected selftest arguments")
	}
	binary, err := os.Executable()
	if err != nil {
		return err
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	report, runErr := selftest.Run(ctx, binary, *out)
	printErr := json.NewEncoder(os.Stdout).Encode(report)
	return errors.Join(runErr, printErr)
}

func runDeploy(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: webcode deploy install|status|token|probe|rollback|issuer")
	}
	mode := args[0]
	f := flag.NewFlagSet("deploy "+mode, flag.ContinueOnError)
	var profile, install string
	switch mode {
	case "install":
		f.StringVar(&profile, "profile", "", "absolute deployment profile JSON")
	case "status", "token", "probe", "rollback", "issuer":
		f.StringVar(&install, "install", "", "absolute installation directory")
	default:
		return errors.New("unknown deploy action")
	}
	if err := f.Parse(args[1:]); err != nil {
		return err
	}
	if f.NArg() != 0 {
		return errors.New("unexpected deploy arguments")
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	switch mode {
	case "install":
		s, err := deploy.Install(ctx, profile)
		if err != nil {
			return err
		}
		return json.NewEncoder(os.Stdout).Encode(map[string]any{"installation_id": s.InstallationID, "phase": s.Phase, "tunnel_id": s.TunnelID, "directory": s.Profile.Directory, "public_url": s.Profile.PublicURL})
	case "status":
		s, r, err := deploy.Status(install)
		if err != nil {
			return err
		}
		return json.NewEncoder(os.Stdout).Encode(map[string]any{"phase": s.Phase, "current": s.Current, "tunnel_id": s.TunnelID, "public_url": r.PublicURL, "last_error": s.LastError})
	case "token":
		token, err := deploy.MintToken(install)
		if err != nil {
			return err
		}
		fmt.Println(token)
		return nil
	case "probe":
		return deploy.ProbeExternal(ctx, install)
	case "rollback":
		return deploy.Rollback(ctx, install)
	case "issuer":
		return deploy.RunIssuer(install)
	}
	return errors.New("unknown deploy action")
}
