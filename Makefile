BIN := ig-parser

.DEFAULT_GOAL := help
.PHONY: help run build fmt vet install restart logs status

help: ## Show targets
	@grep -E '^[a-zA-Z_-]+:.*?## .*$$' $(MAKEFILE_LIST) | awk 'BEGIN{FS=":.*?## "}{printf "  \033[36m%-12s\033[0m %s\n",$$1,$$2}'

run: ## Run locally (PORT / IG_HANDLES / HANDLES_FILE via env)
	go run ./cmd/server

build: ## Build the static binary
	go build -ldflags="-w -s" -o $(BIN) ./cmd/server

fmt: ## gofmt the tree
	go fmt ./...

vet: ## go vet
	go vet ./...

install: build ## Build + install the systemd unit and start it (sudo)
	sudo cp systemd/ig-parser.service /etc/systemd/system/
	sudo systemctl daemon-reload
	sudo systemctl enable --now ig-parser.service
	@systemctl status ig-parser.service --no-pager || true

restart: build ## Rebuild + restart the service (sudo)
	sudo systemctl restart ig-parser.service

logs: ## Follow the service logs
	journalctl -u ig-parser.service -f

status: ## Service status
	systemctl status ig-parser.service --no-pager || true
