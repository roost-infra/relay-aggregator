// Command configcheck renders and validates the production relay
// configuration with the exact parser the relay binary uses.
//
// The tracked configs/roost.yaml intentionally contains the deployment
// placeholder ${ROOST_RELAY_INTERNAL_SERVICE_TOKEN}. deploy.yml renders that
// placeholder from a GitHub secret and validates the rendered file before it
// is uploaded, so a malformed rate card is rejected on the runner instead of
// taking the production service down.
//
// The command never prints the configuration or the substituted value.
package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"regexp"
	"strings"

	"github.com/JingxuanC/relay-aggregator/internal/config"
)

var placeholderPattern = regexp.MustCompile(`\$\{[A-Za-z_][A-Za-z0-9_]*\}`)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "configcheck:", err)
		os.Exit(1)
	}
}

func run() error {
	fs := flag.NewFlagSet("configcheck", flag.ContinueOnError)
	configPath := fs.String("config", "", "path to the YAML configuration to validate")
	outPath := fs.String("out", "", "write the rendered configuration here (mode 0600)")
	renderEnv := fs.String("render-env", "", "environment variable whose ${NAME} placeholder is substituted")
	if err := fs.Parse(os.Args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if *configPath == "" {
		return fmt.Errorf("-config is required")
	}
	raw, err := os.ReadFile(*configPath)
	if err != nil {
		return fmt.Errorf("read %s: %w", *configPath, err)
	}

	validatePath := *configPath
	if *renderEnv != "" {
		if *outPath == "" {
			return fmt.Errorf("-out is required with -render-env")
		}
		value := os.Getenv(*renderEnv)
		if value == "" {
			return fmt.Errorf("environment variable %s is not set or empty", *renderEnv)
		}
		needle := "${" + *renderEnv + "}"
		if !strings.Contains(string(raw), needle) {
			return fmt.Errorf("configuration does not contain the %s placeholder", needle)
		}
		for _, placeholder := range placeholderPattern.FindAllString(string(raw), -1) {
			if placeholder != needle {
				return fmt.Errorf("unresolved placeholder %s (only %s may appear)", placeholder, needle)
			}
		}
		rendered := []byte(strings.ReplaceAll(string(raw), needle, value))
		if len(placeholderPattern.FindAllString(string(rendered), -1)) != 0 {
			return fmt.Errorf("rendered configuration still contains a ${NAME} placeholder")
		}
		// os.WriteFile applies the process umask to the mode; chmod afterwards so
		// the file that holds the rendered token is never group/world readable.
		if err := os.WriteFile(*outPath, rendered, 0o600); err != nil {
			return fmt.Errorf("write %s: %w", *outPath, err)
		}
		if err := os.Chmod(*outPath, 0o600); err != nil {
			return fmt.Errorf("chmod %s: %w", *outPath, err)
		}
		validatePath = *outPath
	}

	cfg, err := config.LoadFile(validatePath)
	if err != nil {
		return fmt.Errorf("invalid configuration: %w", err)
	}
	fmt.Printf("config ok: version=%d upstreams=%d models=%d\n", cfg.Version, len(cfg.Upstreams), len(cfg.Models))
	return nil
}
