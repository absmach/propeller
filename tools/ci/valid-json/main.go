// Copyright (c) Abstract Machines
// SPDX-License-Identifier: Apache-2.0

// Command valid-json rejects malformed replies before jq can discard duplicate
// object names or trailing bytes. Neither input nor parser errors are logged.
package main

import (
	"encoding/json/jsontext"
	"io"
	"os"
)

const maxReply = 64 << 10

func main() {
	data, err := io.ReadAll(io.LimitReader(os.Stdin, maxReply+1))
	if err != nil || len(data) > maxReply || !jsontext.Value(data).IsValid() {
		os.Exit(1)
	}
}
