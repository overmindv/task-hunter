package pipeline

import (
	"strconv"
	"strings"
	"testing"
)

func fragmentedHTML(size int) string {
	return `<main class="statement">` + strings.Repeat("a</x>", size) + "</main>"
}

func TestHTMLCoalescingPreservesText(t *testing.T) {
	t.Parallel()

	for _, size := range []int{1000, 4000, 16000} {
		t.Run(strconv.Itoa(size), func(t *testing.T) {
			t.Parallel()

			got := extractFromHTML(fragmentedHTML(size))
			if got.text != strings.Repeat("a", size) {
				t.Errorf("HTML text differs: got %d bytes, want %d", len(got.text), size)
			}
		})
	}
}

func BenchmarkHTMLCoalescing(b *testing.B) {
	// Лишние закрывающие теги заставляют парсер объединять короткие фрагменты текста.
	for _, size := range []int{1000, 4000, 16000} {
		b.Run(strconv.Itoa(size), func(b *testing.B) {
			payload := fragmentedHTML(size)
			b.SetBytes(int64(len(payload)))
			b.ReportAllocs()

			for b.Loop() {
				if got := extractFromHTML(payload); len(got.text) != size {
					b.Errorf("HTML text length: got %d, want %d", len(got.text), size)

					return
				}
			}
		})
	}
}
