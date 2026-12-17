package losscollector

import (
	"io"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestConsumeRecordsReadsAheadAndDrainsInOrder(t *testing.T) {
	readAhead := make(chan struct{})
	release := make(chan struct{})
	var seen []byte
	done := make(chan error, 1)
	go func() {
		sample := make([]byte, 1)
		done <- consumeRecords(func() ([]byte, error) {
			sample[0]++
			if sample[0] == 3 {
				close(readAhead)
				return nil, io.EOF
			}
			return sample, nil
		}, func(raw []byte) {
			<-release
			seen = append(seen, raw[0])
		})
	}()
	select {
	case <-readAhead:
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("reader stalled behind the handler before the queue filled")
	}
	close(release)
	require.ErrorIs(t, <-done, io.EOF)
	require.Equal(t, []byte{1, 2}, seen)
}
