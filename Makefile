GO ?= go

.PHONY: build test race bench vet fmt run-sim run-fyt discover clean

build:
	$(GO) build -o bin/relay-aggregator ./cmd/relay-aggregator

test:
	$(GO) test ./...

race:
	$(GO) test -race ./...

bench:
	$(GO) test -bench=BenchmarkRouteDecision -benchmem -run='^$$' ./internal/router

vet:
	$(GO) vet ./...

fmt:
	@files=$$(gofmt -l .); if [ -n "$$files" ]; then echo "gofmt needed:"; echo "$$files"; exit 1; fi

run-sim:
	$(GO) run ./cmd/relay-aggregator --simulate --config configs/aggregator.example.yaml

# Real FYT upstream + in-process mock billing platform (local integration).
run-fyt:
	$(GO) run ./cmd/relay-aggregator --mock-platform --storage memory --config configs/fyt.example.yaml

# Probe candidate stations listed in configs/seeds.example.yaml (placeholders).
# Use SEEDS=... PRICES=... OUT=... to override.
discover:
	$(GO) run ./cmd/relay-discover --seeds $(or $(SEEDS),configs/seeds.example.yaml) $(if $(PRICES),--prices $(PRICES)) $(if $(OUT),--out $(OUT))

clean:
	rm -rf bin
