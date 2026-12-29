package sparselake

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSparseDataLakeConfigValidate(t *testing.T) {
	require.Error(t, DefaultSparseDataLakeConfig().Validate(), "no bucket URL")
	require.NoError(t, DefaultTestSparseDataLakeConfig(t.TempDir()).Validate())

	invalid := []func(*SparseDataLakeConfig){
		func(c *SparseDataLakeConfig) { c.BucketURL = "" },
		func(c *SparseDataLakeConfig) { c.MetadataWriteInterval = 0 },
		func(c *SparseDataLakeConfig) { c.WorkBufferSize = 0 },
		func(c *SparseDataLakeConfig) { c.RequestBufferSize = 0 },
	}
	for i, mutate := range invalid {
		config := DefaultTestSparseDataLakeConfig(t.TempDir())
		mutate(&config)
		require.Error(t, config.Validate(), "case %d", i)
	}
}
