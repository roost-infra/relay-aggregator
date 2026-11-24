// Command relay-discover probes candidate OpenAI-compatible relay stations and
// emits an upstream configuration fragment for relay-aggregator.
//
// The tool sends read-only discovery requests: GET /v1/models, optionally GET
// /api/pricing (NewAPI/OneAPI-style metadata) and optionally one small chat
// completion. It never enables an upstream by itself: prices come from an
// operator price table, and the output is a reviewable YAML fragment.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/JingxuanC/relay-aggregator/internal/discovery"
)

func main() {
	var (
		seedsPath      = flag.String("seeds", "", "path to the seed YAML file (required)")
		outPath        = flag.String("out", "", "write the generated configuration fragment to this file")
		pricesPath     = flag.String("prices", "", "path to the operator price table (alternative to -price-book)")
		priceBookPath  = flag.String("price-book", "", "console internal price book, as an http(s) URL or a file path (billing V2: retail + cost)")
		priceBookToken = flag.String("price-book-token", "", "service token for -price-book HTTP fetches (default: $"+discovery.PriceBookTokenEnv+")")
		currency       = flag.String("currency", "CREDIT", "currency for the generated upstream prices")
		timeout        = flag.Duration("timeout", 10*time.Second, "per-request discovery timeout")
		pricing        = flag.Bool("pricing", true, "probe the station /api/pricing metadata endpoint")
		testChat       = flag.Bool("test-chat", false, "send one small chat completion to verify each station")
		testModel      = flag.String("test-model", "", "model used by -test-chat (default: first discovered model)")
		verbose        = flag.Bool("v", false, "print every discovered model")
	)
	flag.Parse()
	if strings.TrimSpace(*seedsPath) == "" {
		fmt.Fprintln(os.Stderr, "relay-discover: -seeds is required")
		flag.Usage()
		os.Exit(2)
	}
	if strings.TrimSpace(*pricesPath) != "" && strings.TrimSpace(*priceBookPath) != "" {
		fmt.Fprintln(os.Stderr, "relay-discover: -prices and -price-book are mutually exclusive")
		os.Exit(2)
	}
	if *outPath != "" && strings.TrimSpace(*pricesPath) == "" && strings.TrimSpace(*priceBookPath) == "" {
		fmt.Fprintln(os.Stderr, "relay-discover: -out requires -prices or -price-book (prices are never taken from the station)")
		os.Exit(2)
	}

	seeds, err := discovery.LoadSeeds(*seedsPath)
	if err != nil {
		fail(err)
	}
	var priceTable *discovery.PriceTable
	if *pricesPath != "" {
		priceTable, err = discovery.LoadPriceTable(*pricesPath)
		if err != nil {
			fail(err)
		}
	}
	var priceBook *discovery.PriceBook
	if *priceBookPath != "" {
		priceBook, err = discovery.LoadPriceBook(*priceBookPath, *priceBookToken)
		if err != nil {
			fail(err)
		}
		fmt.Printf("price book: version=%q models=%d source=%s\n", priceBook.Version, len(priceBook.Models), *priceBookPath)
	}
	prober, err := discovery.NewProber(discovery.ProberOptions{Timeout: *timeout})
	if err != nil {
		fail(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), *timeout*time.Duration(len(seeds)+1))
	defer cancel()

	reports := make([]discovery.Report, 0, len(seeds))
	for _, seed := range seeds {
		if os.Getenv(seed.KeyEnv) == "" {
			reports = append(reports, discovery.Report{Seed: seed, BaseURL: seed.BaseURL, Err: "environment variable " + seed.KeyEnv + " is not set"})
			continue
		}
		reports = append(reports, prober.Discover(ctx, seed, discovery.DiscoverOptions{
			FetchPricing: *pricing,
			ChatModel:    chatModel(*testChat, *testModel),
		}))
	}
	printReports(reports, *verbose)

	if *outPath != "" {
		opts := discovery.RenderOptions{
			Currency: *currency,
			Timeout:  *timeout,
		}
		var rendered discovery.RenderResult
		var renderErr error
		if priceBook != nil {
			rendered, renderErr = discovery.RenderConfigFromBook(reports, priceBook, opts)
		} else {
			rendered, renderErr = discovery.RenderConfig(reports, priceTable, opts)
		}
		if renderErr != nil {
			fail(renderErr)
		}
		if err := os.WriteFile(*outPath, []byte(rendered.YAML), 0o644); err != nil {
			fail(fmt.Errorf("write %s: %w", *outPath, err))
		}
		fmt.Printf("\nwrote %d upstreams / %d models to %s\n", rendered.Upstreams, rendered.Models, *outPath)
		if rendered.PriceVersion != "" {
			fmt.Printf("  price book version: %s\n", rendered.PriceVersion)
			if rendered.PriceBookHash != "" {
				fmt.Printf("  price book hash: %s\n", rendered.PriceBookHash)
			}
			if rendered.SettingsVersion != "" {
				fmt.Printf("  settings version: %s\n", rendered.SettingsVersion)
			}
		}
		for _, warning := range rendered.Warnings {
			fmt.Println("  note:", warning)
		}
	}
}

func chatModel(enabled bool, model string) string {
	if !enabled {
		return ""
	}
	return model
}

func printReports(reports []discovery.Report, verbose bool) {
	reachable := 0
	modelUnion := make(map[string]bool)
	for _, report := range reports {
		fmt.Printf("\n== %s  %s\n", report.Seed.ID, report.BaseURL)
		if report.Err != "" {
			fmt.Println("  error:", report.Err)
			continue
		}
		reachable++
		for _, model := range report.Models {
			modelUnion[model] = true
		}
		fmt.Printf("  models: %d (%s)\n", len(report.Models), report.ModelsLatency.Round(time.Millisecond))
		printModels(report.Models, verbose)
		if report.Pricing != nil {
			if report.Pricing.Available {
				fmt.Printf("  pricing: %d ratios (%s) - raw metadata only, not billing prices\n",
					len(report.Pricing.Ratios), report.Pricing.Latency.Round(time.Millisecond))
			} else {
				fmt.Printf("  pricing: unavailable (%s)\n", report.Pricing.Note)
			}
		}
		if report.Chat != nil {
			if report.Chat.Err != "" {
				fmt.Printf("  chat: FAILED model=%s status=%d: %s\n", report.Chat.Model, report.Chat.HTTPStatus, report.Chat.Err)
			} else {
				fmt.Printf("  chat: ok model=%s status=%d %s tokens_in=%d tokens_out=%d\n",
					report.Chat.Model, report.Chat.HTTPStatus, report.Chat.Latency.Round(time.Millisecond),
					report.Chat.InputTokens, report.Chat.OutputTokens)
			}
		}
	}
	fmt.Printf("\nsummary: %d/%d stations reachable, %d distinct models discovered\n", reachable, len(reports), len(modelUnion))
	if !verbose {
		fmt.Println("hint: use -v to print every model; prices come from a price table, not from the station")
	}
}

func printModels(models []string, verbose bool) {
	const limit = 20
	shown := models
	suffix := ""
	if !verbose && len(models) > limit {
		shown = models[:limit]
		suffix = fmt.Sprintf(", ... (%d more)", len(models)-limit)
	}
	sorted := append([]string(nil), shown...)
	sort.Strings(sorted)
	fmt.Println("   ", strings.Join(sorted, ", ")+suffix)
}

func fail(err error) {
	fmt.Fprintln(os.Stderr, "relay-discover:", err)
	os.Exit(1)
}
