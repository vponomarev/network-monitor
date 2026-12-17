package losscollector

const (
	lossEventSize = 48
	queueSize     = 8192
)

// consumeRecords keeps reading while the handler processes earlier records. A
// full queue applies backpressure to the kernel buffer, where drops are counted.
// The handler receives accepted records in order, including on reader shutdown.
func consumeRecords(next func() ([]byte, error), handle func([]byte)) error {
	type sample struct {
		data [lossEventSize]byte
		size int
	}
	queue := make(chan sample, queueSize)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for rec := range queue {
			handle(rec.data[:rec.size])
		}
	}()
	defer func() {
		close(queue)
		<-done
	}()

	for {
		raw, err := next()
		if err != nil {
			return err
		}
		// ReadInto reuses its buffer. Copy the record before the next read.
		var rec sample
		rec.size = copy(rec.data[:], raw)
		queue <- rec
	}
}
