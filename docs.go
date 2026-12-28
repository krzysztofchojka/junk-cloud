package main

import _ "embed"

// Panel pokazuje tę samą dokumentację, która leży w repozytorium.

//go:embed docs/api.md
var apiDoc []byte

// Tylko dla administratorów, przez API panelu.
//
//go:embed docs/awarie.md
var rescueDoc string

//go:embed clients/junkcloud.js
var jsClient []byte
