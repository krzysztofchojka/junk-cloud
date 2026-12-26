package main

import _ "embed"

// Panel pokazuje tę samą dokumentację, która leży w repozytorium.

//go:embed docs/api.md
var apiDoc []byte

//go:embed clients/junkcloud.js
var jsClient []byte
