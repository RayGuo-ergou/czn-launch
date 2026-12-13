PREFIX ?= $(HOME)/.local
BINDIR ?= $(PREFIX)/bin
GO     ?= go

.PHONY: all czn stub stub-console stdtls tidy install uninstall clean

all: czn stub

# Linux launcher (Chrome-like TLS via utls)
czn:
	$(GO) build -o czn .

# Windows stub, no console window
stub:
	GOOS=windows GOARCH=amd64 $(GO) build -ldflags "-H=windowsgui" -o czn-stub.exe ./stub

# Windows stub with a console window that shows its log
stub-console:
	GOOS=windows GOARCH=amd64 $(GO) build -o czn-stub.exe ./stub

# Launcher with plain Go TLS (try this if the STOVE login keeps getting reset)
stdtls:
	$(GO) build -tags stdtls -o czn .

tidy:
	$(GO) mod tidy

install: all
	install -Dm755 czn $(BINDIR)/czn
	install -Dm755 czn-stub.exe $(BINDIR)/czn-stub.exe

uninstall:
	rm -f $(BINDIR)/czn $(BINDIR)/czn-stub.exe

clean:
	rm -f czn czn-stub.exe
