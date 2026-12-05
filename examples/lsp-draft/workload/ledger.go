package ledger

type Entry struct {
	AccountIdentifier         string
	TransactionSequenceNumber uint64
	OutstandingBalanceCents   int64
}
