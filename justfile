# Go runs in a container; nothing needs installing besides Docker.
gorun := "docker run --rm -u " + `id -u` + ":" + `id -g` + " -e HOME=/tmp -e GOMODCACHE=/gomod -e GOCACHE=/gocache -v mivport-gomod:/gomod -v mivport-gocache:/gocache -v " + justfile_directory() + ":/src -w /src --network host golang:1.26-trixie"

default:
    @just --list

# go <args>, e.g. `just go test ./...`
go *args:
    {{gorun}} go {{args}}

build:
    {{gorun}} go build -o bin/mivport ./cmd/mivport

# Unit tests only
test:
    {{gorun}} go test ./...

# Unit + database integration tests (needs `just up`)
test-all:
    {{gorun}} env MIVPORT_TEST_DATABASE_URL=postgres://mivport:mivport@localhost:5433/mivport go test -count=1 ./...

fmt:
    {{gorun}} gofmt -w cmd internal

vet:
    {{gorun}} go vet ./...

up:
    docker compose up -d --build db api

down:
    docker compose down

logs:
    docker compose logs -f api

migrate:
    docker compose run --rm api migrate

# Import OSM for REGIONS (default DK/NO/SE) into the running database
import: migrate
    docker compose run --rm importer

# Build offline exports into data/exports
export:
    docker compose run --rm exporter

# Load importer/testdata/fixture.osm, check the result, export it
test-import:
    ./importer/test.sh

psql:
    docker compose exec db psql -U mivport mivport

# Production recipes (server, deploy) live in prod.just, kept out of git
import? 'prod.just'
