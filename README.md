# laravel-go-sponsors

[![Go Reference](https://pkg.go.dev/badge/github.com/kitze/laravel-go-sponsors.svg)](https://pkg.go.dev/github.com/kitze/laravel-go-sponsors)
[![Go](https://img.shields.io/badge/Go-1.27+-00ADD8?logo=go&logoColor=white)](https://go.dev)
[![License: MIT](https://img.shields.io/badge/License-MIT-blue.svg)](LICENSE)

Reusable sponsor slot engine for Laravel for Go: atomic FIFO spotlight queue, lifetime locks, daily-shuffled grid slots, Polar activation, and remote feeds.

Built for [Laravel for Go (`go.laravel.com`)](https://go.laravel.com).

## Installation

```bash
go get github.com/kitze/laravel-go-sponsors
```

## Key Features

- Atomic FIFO spotlight booking queue with lifetime slot locks and deterministic daily-shuffled grid placement.
- House sponsor fallbacks when inventory is open plus checkout prefill and Polar order activation helpers.
- Hardened remote sponsor feed hub with stale-while-revalidate caching and SSRF-safe fetching.
- Pluggable persistence store ready for SQL or in-memory testing.

## Quick Start

Register the package in your Laravel for Go `bootstrap/app.go`:

```go
package bootstrap

import (
	"github.com/kitze/laravel-go-sponsors"
	laravel "go.laravel.com"
)

func Options() laravel.Options {
	return laravel.Options{
		Packages: []laravel.Package{
			sponsors.New(),
		},
	}
}

// Retrieve inside any handler:
// svc := sponsors.From(r)
```

## Verification

```bash
go vet ./...
go test -race -count=1 ./...
```

## License

MIT — see [LICENSE](LICENSE).
