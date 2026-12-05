package main

import (
	"encoding/json"
	"errors"
	"flag"
	"os"
	"webcode/internal/gateway"
)

func runNodeLink(args []string) error {
	flags := flag.NewFlagSet("node-link", flag.ContinueOnError)
	nodeID := flags.String("node", "", "existing node alias from webcode identity")
	instance := flags.String("instance", "", "existing persistent instance ID from webcode identity")
	endpoint := flags.String("endpoint", "", "public HTTPS /mcp endpoint of this node")
	out := flags.String("out", "", "absolute new directory for the private enrollment bundle")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return errors.New("unexpected node-link arguments")
	}
	bundle, err := gateway.PrepareHTTPSLink(*nodeID, *instance, *endpoint, *out)
	if err != nil {
		return err
	}
	return json.NewEncoder(os.Stdout).Encode(bundle)
}
