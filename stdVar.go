package ddio

const (
	batchSize     = 256
	writeAttempts = 4
	maxVectors    = 16
	flushBudget   = 256 << 10
	blockSize     = 4096
	spanSize      = 64 * blockSize
)
