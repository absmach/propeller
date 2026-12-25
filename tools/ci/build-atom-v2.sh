#!/usr/bin/env bash
# Copyright (c) Abstract Machines
# SPDX-License-Identifier: Apache-2.0

set -euo pipefail
revision=73bb216c7b9cd93fccf0061a707259a4ac99039c
image="${ATOM_IMAGE:-propeller/atom-v2:73bb216c7}"
if docker image inspect "$image" >/dev/null 2>&1; then
    echo "Using local $image"
    exit 0
fi

src=$(mktemp -d)
trap 'rm -rf "$src"' EXIT
git -C "$src" init -q
git -C "$src" fetch --depth=1 https://github.com/absmach/atom.git "$revision"
git -C "$src" checkout --quiet --detach FETCH_HEAD
test "$(git -C "$src" rev-parse HEAD)" = "$revision"
docker build --target release --build-arg "ATOM_REVISION=$revision" \
    --build-arg ATOM_VERSION=propeller-v2 --tag "$image" "$src"
