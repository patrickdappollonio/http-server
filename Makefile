.PHONY: build prepare test check lint ci archive

build prepare test check lint:
	python3 -B tools/build.py $@

ci:
	python3 -B tools/build.py ci
	python3 -B -m unittest discover -s tests -p test_parity.py
	python3 -B tests/parity.py ./http-server
	python3 -B tests/configuration.py ./http-server
	python3 -B tests/access.py ./http-server --scratch "$${TMPDIR:-/tmp}"
	python3 -B tests/transport.py ./http-server --build-short-drain
	python3 -B tests/lifecycle.py ./http-server

archive:
	python3 -B tools/build.py archive "$$TARGET" "$$VERSION"
