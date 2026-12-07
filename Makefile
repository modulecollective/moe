.PHONY: check-git-boundary
check-git-boundary:
	@hits=$$(grep -RnE 'exec\.Command(Context)?\("git"' \
		--include='*.go' \
		. | grep -v '^\./internal/git/' || true); \
	if [ -n "$$hits" ]; then \
		echo 'Forbidden raw git invocations (route through internal/git or internal/git/gittest):'; \
		echo "$$hits"; \
		exit 1; \
	fi

# The race suite runs as three concurrent go test processes. internal/cli is
# serial and wait-bound, and -timeout applies per test binary, so its tests
# are split in two: shard 1 runs the top-level names matching CLI_RACE_SHARD
# and shard 2 skips them. One pattern used both ways covers every test
# exactly once, whatever it matches. Every other package runs in the third
# target. --output-sync prints each target's output as one block when it
# finishes, and any failing target fails test-race. Needs GNU make 4+.
CLI_RACE_SHARD := ^Test[A-H]
GO_TEST_RACE := go test -race -count=1 -timeout=20m

.PHONY: test-race test-race-cli-1 test-race-cli-2 test-race-rest
test-race:
	@$(MAKE) --no-print-directory -j3 --output-sync=target \
		test-race-cli-1 test-race-cli-2 test-race-rest

test-race-cli-1:
	$(GO_TEST_RACE) -run '$(CLI_RACE_SHARD)' ./internal/cli

test-race-cli-2:
	$(GO_TEST_RACE) -skip '$(CLI_RACE_SHARD)' ./internal/cli

test-race-rest:
	pkgs=$$(go list -f '{{if ne .ImportPath (printf "%s/internal/cli" .Module.Path)}}{{.ImportPath}}{{end}}' ./...) && \
		$(GO_TEST_RACE) $$pkgs
