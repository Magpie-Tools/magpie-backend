# Required checks. See AGENTS.md.

.PHONY: test test-race vet build check test-integration sql-log move-check onboarding

test:
	go test ./... -count=1

test-race:
	go test -race ./... -count=1

vet:
	go vet ./...

build:
	go build -o /dev/null ./cmd/maglane

check: test test-race vet build

# Starts disposable PostgreSQL and Redis containers on free ports, runs the
# suite against them like CI, and removes them. RACE=0 skips the race run.
test-integration:
	scripts/test-integration.sh

# Records per-transaction SQL statement sequences for the tests listed in
# docs/onboarding/sql-log.md. OUT names the digest file to write.
sql-log:
	scripts/sql-log.sh $(OUT)

# Verifies that the working tree is a pure move relative to BASE: the
# rename-only diff. Lists changed, added and removed declarations.
move-check:
	scripts/move-check.sh $(BASE)

# Prints the onboarding measurement for the fixed task set.
onboarding:
	go run ./internal/tools/onboarding
