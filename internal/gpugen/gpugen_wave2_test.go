package gpugen

import (
	"strings"
	"testing"
)

func TestTailDetailPreservesRunnerHeadlineBeforeLongTail(t *testing.T) {
	tw := newTailWriter(tailWriterCap)
	headline := "IMAGE GEN FAILED: CUDA out of memory on cuda:1"
	noise := strings.Repeat("ComfyUI progress line padding 0123456789\n", 20)
	_, _ = tw.Write([]byte("startup ok\n" + headline + "\n" + noise))
	got := tailDetail(tw)
	if !strings.Contains(got, headline) {
		t.Fatalf("tailDetail dropped headline:\ngot:  %q\nwant: %q", got, headline)
	}
	if len(got) > 1100 {
		t.Fatalf("tailDetail exceeded bound: len=%d", len(got))
	}
}
