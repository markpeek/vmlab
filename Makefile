GO?= go
PREFIX?= /usr/local
DESTDIR?=

.PHONY: build fmt test ci test-lab test-storage test-qemu-smoke test-qemu-freebsd test-arm64 install install-skill clean

build:
	mkdir -p bin
	CGO_ENABLED=1 $(GO) build -trimpath -o bin/ ./cmd/...

fmt:
	$(GO) -C tools tool goimports -w ../cmd ../internal ../tests

test:
	$(GO) test ./...

ci:
	GO=$(GO) sh scripts/ci.sh

test-storage:
	VMLAB_STORAGE_TEST=1 $(GO) test -tags=lab ./internal/controller -run '^TestNativeFileStorage$$' -count=1 -v -timeout 5m

test-qemu-smoke:
	$(GO) test -tags=lab ./internal/controller -run '^TestNativeQEMULinuxPanic$$' -count=1 -v -timeout 5m

test-qemu-freebsd:
	$(GO) test -tags=lab ./internal/controller -run '^TestNativeQEMUFreeBSDGuest$$' -count=1 -v -timeout 20m

# Boots a FreeBSD/arm64 image under emulation, without root, on FreeBSD.
test-arm64:
	$(GO) test -tags=lab ./internal/controller -run '^TestNativeEmulatedARM64$$' -count=1 -v -timeout 20m

test-lab: build
	sh scripts/test-lab.sh

# Uses the binaries from a previous make when they exist, so "make && sudo
# make install" works when root's PATH has no go. Run make after changes.
install:
	@for b in vmlab vmlabd vmlab-supervise vmlab-console; do [ -x bin/$$b ] || { $(MAKE) build; break; }; done
	sh scripts/install.sh "$(PREFIX)" "$(DESTDIR)"

install-skill:
	test -n "$(CODEX_SKILLS_DIR)"
	install -d $(CODEX_SKILLS_DIR)/vmlab/agents $(CODEX_SKILLS_DIR)/vmlab/references
	install -m 0644 skills/vmlab/SKILL.md $(CODEX_SKILLS_DIR)/vmlab/
	install -m 0644 skills/vmlab/agents/openai.yaml $(CODEX_SKILLS_DIR)/vmlab/agents/
	install -m 0644 skills/vmlab/references/*.md $(CODEX_SKILLS_DIR)/vmlab/references/

clean:
	rm -rf bin coverage
