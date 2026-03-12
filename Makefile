# Makefile
.PHONY: build run stop clean

build:
	docker build -t ftp-server .

run: build
	docker-compose up -d

stop:
	docker-compose down

clean: stop
	docker rmi ftp-server

logs:
	docker-compose logs -f