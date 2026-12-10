.PHONY: dev runtime login licenses check-licenses test-licenses build build-app test test-runtime test-login check

BUILD_TYPE ?= development
PYTHON ?= python3

LOGIN_OS := $(shell go env GOOS)
ifeq ($(LOGIN_OS),darwin)
LOGIN_HELPER = $(CURDIR)/build/login/ytmgo Account Login.app/Contents/MacOS/ytmgo-account-login
else
LOGIN_HELPER = $(CURDIR)/build/login/ytmgo-account-login$(if $(filter windows,$(LOGIN_OS)),.exe,)
endif

dev: runtime login
	YTMGO_RUNTIME_DIR="$(CURDIR)/build/runtime" YTMGO_LOGIN_HELPER="$(LOGIN_HELPER)" go tool mygo dev

runtime:
	"$(PYTHON)" scripts/runtime/prepare.py

login:
	"$(PYTHON)" scripts/login/prepare.py

licenses: runtime login
	"$(PYTHON)" scripts/licensing/prepare.py

check-licenses: licenses
	"$(PYTHON)" scripts/licensing/prepare.py --verify

test-licenses:
	"$(PYTHON)" -m unittest discover -s scripts/licensing -p 'test_*.py'

build: licenses
	"$(PYTHON)" scripts/login/prepare.py --verify
	"$(PYTHON)" scripts/release/build.py --kind $(BUILD_TYPE)
	"$(PYTHON)" scripts/licensing/prepare.py --verify-build

build-app: licenses
	"$(PYTHON)" scripts/login/prepare.py --verify
	"$(PYTHON)" scripts/release/build.py --kind $(BUILD_TYPE) --skip-dmg
	"$(PYTHON)" scripts/licensing/prepare.py --verify-build
	CGO_ENABLED=0 go build -o build/release/update-package ./cmd/update-package

test:
	go test ./...

test-runtime: runtime
	"$(PYTHON)" scripts/runtime/test_runtime_manifest.py
	"$(PYTHON)" scripts/runtime/test_protocol_version.py
	"$(PYTHON)" scripts/runtime/run_tests.py

test-login:
	"$(PYTHON)" -m unittest discover -s scripts/login -p 'test_*.py'

check: test test-runtime test-login test-licenses check-licenses
	go vet ./...
	go tool mygo i18n check

# Website: render the real UI with the fictional site catalogue, encode the
# screenshots, then build one static page per language into site/dist.
site-shots:
	rm -rf build/site-shots
	YTMGO_SITE_SHOTS_DIR=$(CURDIR)/build/site-shots go test -run TestSiteScreenshots -count=1 .
	python3 -I site/tools/encode_shots.py build/site-shots

site:
	go run ./site/gen

.PHONY: site site-shots
