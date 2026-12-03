package gateway

import (
	"context"
	"unicode"
	"unicode/utf8"
)

// Chunk is one piece of a streamed response. A chunk with a non-nil Err is
// the last one sent: the stream failed mid-way (connection dropped, provider
// overloaded, ctx done) and Text is empty.
//
// A stream that completes sends a last chunk with End set and no Text: the
// response's metadata (Model, StopReason, Usage; End.Text is empty), known
// only once generation is over. The gateway bills from End.Usage. Readers
// that only print text can ignore it: its Text is "".
type Chunk struct {
	Text string
	Err  error
	End  *Response
}

// Streamer is implemented by providers that can stream a response as it is
// generated. It is optional: Stream falls back to Complete for providers
// that don't implement it.
//
// An error before any output (bad request, auth, rate limit) is returned
// directly and no channel is created. After that, errors arrive as the last
// Chunk. The channel is closed when the response ends or ctx is done, so the
// sending goroutine never outlives the caller's interest.
type Streamer interface {
	Stream(ctx context.Context, req Request) (<-chan Chunk, error)
}

// Stream returns p's response as a channel of chunks: natively when p
// implements Streamer, otherwise by calling Complete and handing the text
// out word by word. Callers range over the channel either way and check
// each chunk's Err.
func Stream(ctx context.Context, p Provider, req Request) (<-chan Chunk, error) {
	if s, ok := p.(Streamer); ok {
		return s.Stream(ctx, req)
	}
	return streamWords(ctx, p, req)
}

// streamWords is the fallback for providers without native streaming: the
// whole response is fetched first, then sent one word at a time, then an
// End chunk with the metadata. Concatenating every chunk's Text gives back
// the full text, whitespace included.
func streamWords(ctx context.Context, p Provider, req Request) (<-chan Chunk, error) {
	resp, err := p.Complete(ctx, req)
	if err != nil {
		return nil, err
	}

	out := make(chan Chunk) // unbuffered: each word is handed over when the reader is ready
	go func() {
		defer close(out)
		for _, word := range splitWords(resp.Text) {
			if !Send(ctx, out, Chunk{Text: word}) {
				return
			}
		}
		end := resp
		end.Text = ""
		Send(ctx, out, Chunk{End: &end})
	}()
	return out, nil
}

// Send delivers c on out unless ctx is done first, and reports whether it
// was delivered. Every producer of a Chunk channel sends through it, so a
// reader that stops reading never leaves the producer blocked forever.
//
// select picks at random when both cases are ready, so after cancel a send
// could still win again and again; checking ctx first caps that at zero.
func Send(ctx context.Context, out chan<- Chunk, c Chunk) bool {
	if ctx.Err() != nil {
		return false
	}
	select {
	case out <- c:
		return true
	case <-ctx.Done():
		return false
	}
}

// splitWords cuts s into chunks of "word + following whitespace". Leading
// whitespace stays with the first chunk, so strings.Join(chunks, "") == s.
func splitWords(s string) []string {
	var chunks []string
	start := 0
	inSpace := true // treat leading whitespace as part of the first chunk
	for i, r := range s {
		space := unicode.IsSpace(r)
		if !space && inSpace && i > start && hasNonSpace(s[start:i]) {
			chunks = append(chunks, s[start:i])
			start = i
		}
		inSpace = space
	}
	if start < len(s) {
		chunks = append(chunks, s[start:])
	}
	return chunks
}

// hasNonSpace reports whether s contains a non-whitespace rune.
func hasNonSpace(s string) bool {
	for len(s) > 0 {
		r, size := utf8.DecodeRuneInString(s)
		if !unicode.IsSpace(r) {
			return true
		}
		s = s[size:]
	}
	return false
}
