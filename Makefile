.PHONY: build install

build:
	go build -o labwatch .

install: build
	systemctl stop labwatch.service
	cp labwatch /usr/local/bin/labwatch
	systemctl start labwatch.service
