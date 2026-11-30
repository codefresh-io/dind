GO_DIR := dind-cleaner

# With TEST_IMAGE set, the integration tests run against that image and build nothing.
ifndef TEST_IMAGE
override TEST_IMAGE := dind-test:local
BUILD_TEST_IMAGE := image
endif

.PHONY: test lint image docker-behaviour integration

test:
	bash -n run.sh
	cd $(GO_DIR) && go vet ./... && go vet -tags integration ./integration/... && go test -race ./...

lint:
	cd $(GO_DIR) && golangci-lint run ./...

image:
	docker build -t $(TEST_IMAGE) .

docker-behaviour: $(BUILD_TEST_IMAGE)
	cd $(GO_DIR) && DIND_TEST_IMAGE=$(TEST_IMAGE) go test -tags integration -count=1 -timeout 30m -v -run 'TestEnvironment|TestDocker' ./integration/...

integration: $(BUILD_TEST_IMAGE)
	cd $(GO_DIR) && DIND_TEST_IMAGE=$(TEST_IMAGE) go test -tags integration -count=1 -timeout 60m -v ./integration/... $(ARGS)
