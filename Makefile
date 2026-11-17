GO?= go
PREFIX?= /usr/local
DESTDIR?=

.PHONY: build fmt test ci test-lab test-storage install install-skill clean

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
	BHYVE_LAB_STORAGE_TEST=1 $(GO) test -tags=lab ./internal/controller -run '^TestNativeFileStorage$$' -count=1 -v -timeout 5m

test-lab: build
	sh scripts/test-lab.sh

install: build
	sh scripts/install.sh "$(PREFIX)" "$(DESTDIR)"

install-skill:
	test -n "$(CODEX_SKILLS_DIR)"
	install -d $(CODEX_SKILLS_DIR)/bhyve-lab/agents $(CODEX_SKILLS_DIR)/bhyve-lab/references
	install -m 0644 skills/bhyve-lab/SKILL.md $(CODEX_SKILLS_DIR)/bhyve-lab/
	install -m 0644 skills/bhyve-lab/agents/openai.yaml $(CODEX_SKILLS_DIR)/bhyve-lab/agents/
	install -m 0644 skills/bhyve-lab/references/*.md $(CODEX_SKILLS_DIR)/bhyve-lab/references/

clean:
	rm -rf bin coverage
