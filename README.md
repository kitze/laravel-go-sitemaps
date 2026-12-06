# laravel-go-sitemaps

[![Go Reference](https://pkg.go.dev/badge/github.com/kitze/laravel-go-sitemaps.svg)](https://pkg.go.dev/github.com/kitze/laravel-go-sitemaps)
[![Go](https://img.shields.io/badge/Go-1.27+-00ADD8?logo=go&logoColor=white)](https://go.dev)
[![License: MIT](https://img.shields.io/badge/License-MIT-blue.svg)](LICENSE)

Strict XML 1.0 sitemap and Google Image Sitemap generator (50k/50 MiB limits, ETag/304), robots.txt builder, and IndexNow client for Laravel for Go.

Built for [Laravel for Go (`go.laravel.com`)](https://go.laravel.com).

## Installation

```bash
go get github.com/kitze/laravel-go-sitemaps
```

## Key Features

- Strict XML 1.0 `sitemap.xml` and sitemap index builders enforcing 50,000-URL and 50 MiB protocol limits.
- Google Image Sitemap extension support plus ETag / `304 Not Modified` cached HTTP responses.
- Fluent `robots.txt` rule builder (`NewRobots`) with per-agent allow/disallow and sitemap directives.
- Batched IndexNow submission client and key verification route helper.

## Quick Start

Register the package in your Laravel for Go `bootstrap/app.go`:

```go
package bootstrap

import (
	"github.com/kitze/laravel-go-sitemaps"
	laravel "go.laravel.com"
)

func Options() laravel.Options {
	return laravel.Options{
		Packages: []laravel.Package{
			sitemaps.New(),
		},
	}
}

// Retrieve inside any handler:
// sm := sitemaps.From(r)
```

## Verification

```bash
go vet ./...
go test -race -count=1 ./...
```

## License

MIT — see [LICENSE](LICENSE).
