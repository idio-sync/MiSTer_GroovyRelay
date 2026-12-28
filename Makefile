.PHONY: build build-bridge build-fake build-groovypi test test-integration lint clean nlc-vectors

build: build-bridge build-fake

build-bridge:
	go build -o mister-groovy-relay ./cmd/mister-groovy-relay

build-fake:
	go build -o fake-mister ./cmd/fake-mister

# The receiver for a Raspberry Pi 4. See appliance/groovypi/README.md.
build-groovypi:
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -o groovypi-receiver ./cmd/groovypi-receiver

test:
	go test ./...

test-integration:
	go test -tags=integration ./tests/integration/...

lint:
	go vet ./...

clean:
	rm -f mister-groovy-relay fake-mister groovypi-receiver

nlc-vectors:
	bash tools/nlcvectors/gen.sh
