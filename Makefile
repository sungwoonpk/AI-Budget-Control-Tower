.PHONY: build test race cover lint fmt vet vuln check clean db-up db-down stack-up stack-down smoke

# A throwaway PostgreSQL for the tests, on a port that will not clash with a real one.
TEST_DB_URL ?= postgres://postgres:tower@localhost:55432/postgres
export TOWER_TEST_DATABASE_URL ?= $(TEST_DB_URL)

build:
	go build -trimpath -o bin/tower ./cmd/tower

test:
	go test ./... -count=1

race:
	go test -race ./... -count=1

# Coverage with the race detector on, as CI runs it.
cover:
	go test -race ./... -count=1 -coverprofile=cover.out -coverpkg=./...
	go tool cover -func=cover.out | tail -1

fmt:
	gofmt -w .

vet:
	go vet ./...

lint:
	@test -z "$$(gofmt -l .)" || (echo "these files need gofmt:"; gofmt -l .; exit 1)
	go vet ./...
	staticcheck ./...
	errcheck -ignoretests -exclude .errcheck-excludes ./...
	gosec -quiet ./...

vuln:
	govulncheck ./...

check: lint race

# Start (or restart) the test database. The tests need it; without it they skip and say so.
db-up:
	-docker rm -f tower-test-pg >/dev/null 2>&1
	docker run -d --name tower-test-pg -e POSTGRES_PASSWORD=tower -p 55432:5432 postgres:16-alpine
	@until docker exec tower-test-pg pg_isready -U postgres >/dev/null 2>&1; do sleep 1; done
	@echo "test database ready: $(TEST_DB_URL)"

db-down:
	-docker rm -f tower-test-pg

# The whole product with Postgres, a mail catcher and Keycloak: http://localhost:8080
stack-up:
	docker compose -f deploy/compose.yaml up -d --build --wait

# With the stack up: send a month of simulated Claude Code telemetry to the receiver. DAYS=7 for less.
DAYS ?= 30
simulate:
	docker compose -f deploy/compose.yaml run --rm simulate simulate -org kestrel-labs -endpoint http://tower:4318 -days $(DAYS)

stack-down:
	docker compose -f deploy/compose.yaml down -v

# Check the running stack the way a person would use it.
smoke:
	scripts/smoke.sh

clean:
	rm -rf bin cover.out
