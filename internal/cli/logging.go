package cli

import (
	"log/slog"
	"os"

	"github.com/go-logr/logr"
	"k8s.io/klog/v2"
	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"
)

func setupLogging(level slog.Level) {
	h := slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: level})
	slog.SetDefault(slog.New(h))
	l := logr.FromSlogHandler(h)
	ctrllog.SetLogger(l)
	klog.SetSlogLogger(slog.New(h))
}
