.PHONY: test cover cover-pg cover-chronicled fuzz bench lint check fmt vet tidy clean help

test: ## Run unit tests with race detector (pgstore/chronicled skip integration without CHRONICLE_TEST_DSN)
	go test -race -timeout 120s ./...
	cd pgstore && go test -race -timeout 300s ./...
	cd chronicled && go test -race -timeout 300s ./...
	cd examples && go build ./...

cover: ## Run tests and open an HTML coverage report
	go test -coverprofile=coverage.out -coverpkg=./... ./...
	go tool cover -html=coverage.out -o coverage.html
	@echo "wrote coverage.html"

cover-pg: ## Coverage for the Postgres adapter (needs CHRONICLE_TEST_DSN)
	cd pgstore && go test -coverprofile=coverage.out -timeout 300s ./... && \
		go tool cover -func=coverage.out | tail -1

cover-chronicled: ## Coverage for the REST service (integration paths need CHRONICLE_TEST_DSN)
	cd chronicled && go test -coverprofile=coverage.out -coverpkg=./... -timeout 300s ./... && \
		go tool cover -func=coverage.out | tail -1

fuzz: ## Fuzz the write path for 30s
	go test -run=^$$ -fuzz=^FuzzPutSequence$$ -fuzztime=30s .

bench: ## Run benchmarks
	go test -run=^$$ -bench=. -benchmem ./...
	cd pgstore && go test -run=^$$ -bench=. -benchmem -benchtime=200x -timeout 600s ./...

lint: ## Run golangci-lint and the ast-grep rules (both must be installed)
	golangci-lint run
	GOOS=js GOARCH=wasm golangci-lint run
	(cd chronicled && golangci-lint run)
	(cd examples && golangci-lint run)
	(cd pgstore && golangci-lint run)
	ast-grep test --skip-snapshot-tests
	ast-grep scan

check: lint test ## Run every CI check that does not need the network
	go mod tidy -diff
	(cd chronicled && go mod tidy -diff)
	(cd examples && go mod tidy -diff)
	(cd pgstore && go mod tidy -diff)
	test -z "$$(gofmt -s -l .)"
	go vet ./...
	GOOS=js GOARCH=wasm go vet ./...
	(cd chronicled && go vet ./...)
	(cd examples && go vet ./...)
	(cd pgstore && go vet ./...)
	go fix -diff ./...
	GOOS=js GOARCH=wasm go fix -diff ./...
	(cd chronicled && go fix -diff ./...)
	(cd examples && go fix -diff ./...)
	(cd pgstore && go fix -diff ./...)

fmt: ## Format code
	gofmt -s -w .

vet: ## Vet every module
	go vet ./...
	cd pgstore && go vet ./...
	cd chronicled && go vet ./...
	cd examples && go vet ./...

tidy: ## Tidy modules
	go mod tidy
	cd pgstore && go mod tidy
	cd chronicled && go mod tidy
	cd examples && go mod tidy

clean: ## Remove build artifacts
	rm -rf bin coverage.out coverage.html pgstore/coverage.out chronicled/coverage.out

help: ## Show this help
	@grep -E '^[a-zA-Z_-]+:.*?## .*$$' $(MAKEFILE_LIST) | \
		awk 'BEGIN {FS = ":.*?## "}; {printf "  \033[36m%-10s\033[0m %s\n", $$1, $$2}'
