.PHONY: test coverage lint tidy build setup install-hooks fmt fmt-check fix-check pre-commit-check

# Run tests with coverage
test:
	go test -race -coverprofile=coverage.txt -covermode=atomic ./...

# Check coverage thresholds (per-file, per-package, total)
coverage: test
	go-test-coverage --config .testcoverage.yml

# Run linter
lint:
	golangci-lint run

# Check go.mod and go.sum are tidy
tidy:
	go mod tidy
	git diff --exit-code go.mod go.sum

# Format all Go code
fmt:
	@echo "Formatting Go code..."
	@gofmt -w .
	@echo "Code formatted successfully!"

# Check if code is formatted (use before committing)
fmt-check:
	@echo "Checking code formatting..."
	@if [ -n "$$(gofmt -l .)" ]; then \
		echo "❌ Unformatted files found:"; \
		gofmt -l .; \
		echo "Run 'make fmt' to fix formatting"; \
		exit 1; \
	fi
	@echo "✅ All code is properly formatted!"

# Check that go fix has nothing to modernise. The tag adds the E2E tests.
fix-check:
	@echo "Checking go fix..."
	@if ! go fix -diff -tags e2e ./...; then \
		echo "Run 'go fix -tags e2e ./...' and commit the changes shown above"; \
		exit 1; \
	fi

# Run all pre-commit checks (format, go fix, lint, tidy, test)
pre-commit-check: fmt-check fix-check
	@echo "Running linter..."
	@golangci-lint run
	@echo "Checking go.mod/go.sum..."
	@go mod tidy && git diff --exit-code go.mod go.sum
	@echo "Running tests..."
	@go test -race ./...
	@echo ""
	@echo "✅ All pre-commit checks passed! Safe to commit."

# Build binary
BINARY ?= bunny-api-proxy
build:
	go build -o $(BINARY) ./cmd/bunny-api-proxy

# Setup development environment (run once after cloning)
setup: install-hooks
	@echo "Development environment ready!"

# Install git hooks via lefthook. tools/go.mod pins its version.
install-hooks:
	@echo "Installing lefthook..."
	@cd tools && GOBIN=$(shell go env GOPATH)/bin go install tool
	@echo "Installing git hooks..."
	@$(shell go env GOPATH)/bin/lefthook install
	@echo "Git hooks installed successfully!"
