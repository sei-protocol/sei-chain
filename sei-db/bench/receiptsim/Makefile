BINARY := bin/receiptsim
MODULE_ROOT ?= $(shell git -C "$(CURDIR)" rev-parse --show-toplevel)
CMD_DIR := ./sei-db/bench/receiptsim/cmd/receiptsim

.PHONY: build
build:
	@mkdir -p "$(CURDIR)/bin"
	cd "$(MODULE_ROOT)" && go build -o "$(CURDIR)/$(BINARY)" "$(CMD_DIR)"

.PHONY: clean
clean:
	rm -f "$(CURDIR)/$(BINARY)"
