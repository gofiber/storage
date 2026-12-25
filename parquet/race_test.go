//go:build race

package parquet

func init() { underRace = true }
