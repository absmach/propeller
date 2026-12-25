// Copyright (c) Abstract Machines
// SPDX-License-Identifier: Apache-2.0

// Command evaluate assembles the CI fixture with the Manager's pinned Wasmtime.
// The wat2wasm tool from WABT only supports core modules.
package main

import (
	_ "embed"
	"log"
	"os"

	"github.com/bytecodealliance/wasmtime-go/v48"
)

//go:embed evaluate.wat
var source string

func main() {
	wasm, err := wasmtime.Wat2Wasm(source)
	if err != nil {
		log.Fatal(err)
	}
	if _, err := os.Stdout.Write(wasm); err != nil {
		log.Fatal(err)
	}
}
