package webrtc

import (
	"context"
	"errors"
	"time"

	"github.com/mengelbart/mrtp/v2/pipeline"
	"github.com/mengelbart/mrtp/v2/webrtc/internal/forward"
)

func timeoutCtx() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), 100*time.Millisecond)
}

func newTestRates() *forward.Rates { return forward.NewRates(2) }

func asFormatChange(err error) (*pipeline.FormatChangeError, bool) {
	return errors.AsType[*pipeline.FormatChangeError](err)
}
