//go:build windows

package main

// The ODBC driver is only registered on Windows, where the service runs and
// where it needs no cgo. Other platforms can build and test the rest.
import _ "github.com/alexbrainman/odbc"
