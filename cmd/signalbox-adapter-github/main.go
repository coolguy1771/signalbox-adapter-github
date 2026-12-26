// Command signalbox-adapter-github is a Signalbox worker for github.
package main

import (
	"github.com/coolguy1771/signalbox-sdk/adapter"

	"github.com/coolguy1771/signalbox-adapter-github/internal/github"
)

func main() { adapter.Main(github.Adapter{}) }
