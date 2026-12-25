// Copyright (c) Abstract Machines
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"testing"

	"github.com/bytecodealliance/wasmtime-go/v48"
	"github.com/stretchr/testify/require"
)

func TestEvaluateComponent(t *testing.T) {
	t.Parallel()

	wasm, err := wasmtime.Wat2Wasm(source)
	require.NoError(t, err)

	config := wasmtime.NewConfig()
	config.SetWasmComponentModel(true)
	engine := wasmtime.NewEngineWithConfig(config)
	defer engine.Close()

	component, err := wasmtime.NewComponent(engine, wasm)
	require.NoError(t, err)
	defer component.Close()

	store := wasmtime.NewStore(engine)
	defer store.Close()
	linker := wasmtime.NewComponentLinker(engine)
	defer linker.Close()

	instance, err := linker.Instantiate(store, component)
	require.NoError(t, err)
	export := instance.GetExportIndex(store, nil, "evaluate")
	require.NotNil(t, export)
	export.Close()
}
