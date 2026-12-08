.PHONY: vet test build fmt

fmt:
	gofmt -w .

vet:
	go vet ./...

test:
	go test -race -count=1 ./...

build:
	go build -o go-impact .
