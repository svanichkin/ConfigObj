# configobj (Go)

Go port of Python ConfigObj (5.x): reads/writes ini-like configs with nested sections, preserved comments, list values, `unrepr`, and interpolation.

## Install

```bash
go get github.com/svanichkin/configobj
```

## Quick start

```go
package main

import (
	"os"

	"github.com/svanichkin/configobj"
)

func main() {
	cfg, err := configobj.Load("reticulum.conf")
	if err != nil {
		panic(err)
	}

	root := cfg.Section("root")
	path, _ := root.Get("path")
	_ = path

	_, _ = cfg.WriteTo(os.Stdout)
}
```

## Tests

- `go test ./...`
- Optional parity oracle tests require `python3` (scripts live under `testdata/oracle/`).
