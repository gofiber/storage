module github.com/gofiber/storage/middleware/compression

go 1.26.0

// The tests run over the Memory driver as it is in this repository.
replace github.com/gofiber/storage/memory/v2 => ../../memory

require (
	github.com/gofiber/storage/memory/v2 v2.1.2
	github.com/klauspost/compress v1.21.0
	github.com/pierrec/lz4/v4 v4.1.35
	github.com/stretchr/testify v1.12.1
)

require go.yaml.in/yaml/v3 v3.0.6 // indirect
