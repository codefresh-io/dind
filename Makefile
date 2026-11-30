TEST_IMAGE ?= dind-test:local
TEST_MKFS_IMAGE ?= dind-test-mkfs:local
GO_DIR := dind-cleaner

.PHONY: test lint image docker-behaviour integration

test:
	bash -n run.sh
	cd $(GO_DIR) && go vet ./... && go vet -tags integration ./integration/... && go test -race ./...

lint:
	cd $(GO_DIR) && golangci-lint run ./...

image:
	docker build -t $(TEST_IMAGE) .
	printf 'FROM $(TEST_IMAGE)\nRUN apk add --no-cache e2fsprogs\n' | docker build -t $(TEST_MKFS_IMAGE) -

docker-behaviour: image
	cd $(GO_DIR) && DIND_TEST_IMAGE=$(TEST_IMAGE) DIND_TEST_MKFS_IMAGE=$(TEST_MKFS_IMAGE) go test -tags integration -count=1 -timeout 30m -v -run 'TestEnvironment|TestDocker' ./integration/...

integration: image
	cd $(GO_DIR) && DIND_TEST_IMAGE=$(TEST_IMAGE) DIND_TEST_MKFS_IMAGE=$(TEST_MKFS_IMAGE) go test -tags integration -count=1 -timeout 60m -v ./integration/... $(ARGS)
