# Build Windows executable from macOS
build:
    GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build -o now-playing.exe -ldflags="-s -w" .
    @echo "✓ Built now-playing.exe for Windows"
    @ls -lh now-playing.exe

# Build and show detailed info
build-verbose:
    GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build -v -o now-playing.exe -ldflags="-s -w" .
    @echo "✓ Built now-playing.exe for Windows"
    @file now-playing.exe
    @ls -lh now-playing.exe

# Clean build artifacts
clean:
    rm -f now-playing.exe
    @echo "✓ Cleaned build artifacts"

# Download dependencies
deps:
    go mod download
    go mod tidy
    @echo "✓ Dependencies updated"

# Build for local testing (macOS)
build-local:
    go build -o now-playing .
    @echo "✓ Built now-playing for macOS (testing only)"
