package programs

import _ "embed"

//go:embed v0.json
var SchemaV0 []byte

//go:embed programs.dslb
var Bytecode []byte
