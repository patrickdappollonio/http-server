.PHONY: build prepare test check lint ci archive parity journeys release-tools test-tools

builder = blood run tools/build/main.blood --
mirror = BLOOD_PKG_OFFICIAL_REPO=$$($(builder) repo) && export BLOOD_PKG_OFFICIAL_REPO
tools = $(CURDIR)/.build

build prepare test check lint:
	$(builder) $@

archive:
	$(builder) archive "$$TARGET" "$$VERSION"

parity:
	mkdir -p "$(tools)"
	cd tests/parity && blood build -o "$(tools)/parity"

journeys:
	mkdir -p "$(tools)"
	$(mirror) && \
		cd tests/journeys && blood pkg fetch && blood build -o "$(tools)/journeys"
	$(builder) short-drain "$(tools)/short-drain"
	.build/journeys "$(CURDIR)/http-server" --short-drain-binary "$(tools)/short-drain"

release-tools:
	mkdir -p "$(tools)"
	$(mirror) && \
		(cd tools/build/archive && blood pkg fetch && blood build -o "$(tools)/archive") && \
		(cd tools/release && blood pkg fetch && blood build -o "$(tools)/release")

test-tools: export HTTP_SERVER_ARCHIVE := $(tools)/archive
test-tools: release-tools
	$(mirror) && \
		for pkg in tools/build tools/build/archive tools/release tools/smoke tests/parity tests/benchmark tests/journeys; do \
			(cd "$$pkg" && if test -f package.lock; then blood pkg fetch; fi && blood test) || exit 1; \
		done

ci: test-tools parity
	$(builder) ci
	.build/parity ./http-server
	$(MAKE) journeys
