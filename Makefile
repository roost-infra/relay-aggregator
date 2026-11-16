GO ?= go

.PHONY: build test race bench vet fmt run-sim clean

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

clean:
	rm -rf bin
