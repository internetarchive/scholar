# let's all make scholar trawler
# this makefile shamelessly stolen from blobproc. i have no shame.

# To version a release use `git tag trawler-1.2.3` and rebuild.

SHELL := /bin/bash
TARGETS := trawler # maybe, eventually: cdx spn
MAKEFLAGS := --jobs=$(shell nproc)
VERSION := $(shell git describe --tags --match='trawler/v*' | cut -d 'v' -f2 | cut -d'-' -f1)

.PHONY: all
all: $(TARGETS)

# CGO_ENABLED=1 so go-fitz (pulled in via blobproc/pdfextract) links the
# bundled MuPDF static archive at build time. With CGO_ENABLED=0 go-fitz falls
# back to its purego implementation, which dlopen()s libffi.so.8 + libmupdf.so
# at runtime and panics in init() on hosts that lack them. glibc stays
# dynamically linked; the deploy target must have glibc >= build host glibc.
# (Matches blobproc/Makefile.)

trawler: main.go
	CGO_ENABLED=1 go build -ldflags="-X main.version=$(VERSION)" -o $@ $<

.PHONY: test
test:
	go test -short -v -cover ./...

# Tests that need a real Postgres (currently fcdump's). Starts a throwaway
# postgres:17 in podman, runs the tests against it, and removes it.
TEST_PG_NAME := trawler-test-pg
TEST_PG_PORT := 55432

.PHONY: test-db
test-db:
	podman run -d --rm --name $(TEST_PG_NAME) -e POSTGRES_PASSWORD=test \
		-p 127.0.0.1:$(TEST_PG_PORT):5432 docker.io/library/postgres:17
	trap 'podman stop $(TEST_PG_NAME) >/dev/null' EXIT; \
	for i in $$(seq 30); do \
		podman exec $(TEST_PG_NAME) pg_isready -U postgres -h 127.0.0.1 >/dev/null 2>&1 && break; \
		sleep 1; \
	done; \
	FCDUMP_TEST_DSN="postgres://postgres:test@127.0.0.1:$(TEST_PG_PORT)/postgres?sslmode=disable" \
		go test -v -race -count=1 -run DB ./fcdump/

.PHONY: cover
cover:
	go test -v -coverprofile=coverage.out -cover ./...
	go tool cover -html=coverage.out -o coverage.html
	# open coverage.html

.PHONY: clean
clean:
	rm -f $(TARGETS)
	rm -f coverage.out
	rm -f coverage.html
