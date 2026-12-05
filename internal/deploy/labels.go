package deploy

import (
	"errors"
	"fmt"
	"strings"
)

func unitNames(p Profile) (app, tunnel, issuer string) {
	base := p.Application + "." + p.Name
	return "dev." + base + ".app", "dev." + base + ".tunnel", "dev." + base + ".issuer"
}

func forbiddenLabels() []string {
	return []string{
		"com.cpaplus-unified.cloudflared",
		"com.cpaplus-unified.caddy",
		"com.cpaplus-unified.cliproxyapi",
		"com.cpaplus-unified.kiro",
		"com.cpaplus-unified.sub2api-patches",
		"dev.rn.mcp",
		"ai.hermes.gateway",
	}
}

func assertSafeLabel(label string) error {
	for _, existing := range forbiddenLabels() {
		if label == existing {
			return fmt.Errorf("refusing to manage existing service %s", label)
		}
	}
	if !strings.HasPrefix(label, "dev.webcode.") && !strings.HasPrefix(label, "dev.agentdock.") {
		return errors.New("installer may only create its own LaunchAgent labels")
	}
	return nil
}
