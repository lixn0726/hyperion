module hyperion/sandbox/quickjs

go 1.26.3

require (
	github.com/fastschema/qjs v0.0.6
	hyperion v0.0.0
)

require github.com/tetratelabs/wazero v1.9.0 // indirect

replace hyperion => ../..
