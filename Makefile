BINARY := bin/ai-control

.PHONY: all build test vet clean

all: build

build:
	@mkdir -p bin
	CGO_ENABLED=0 go build -o $(BINARY) ./cmd/ai-control

test:
	CGO_ENABLED=0 go test -v ./...

vet:
	CGO_ENABLED=0 go vet ./...

clean:
	rm -rf bin
