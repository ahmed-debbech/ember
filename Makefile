build:
	CGO_ENABLED=0 go build -o bin/ci-master ./master
	CGO_ENABLED=0 go build -o bin/ci-slave ./slave
