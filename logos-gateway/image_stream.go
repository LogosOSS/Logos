package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
)

// Shorten large string values only in the metadata copy. The client stream
// carries the complete image. Bounds apply independently to the retained
// provider usage object, field names, and projected JSON metadata.
type imageProjection struct {
	data                              []byte
	start                             int
	quoted, escaped, elided, overflow bool
}

func (p *imageProjection) put(b byte) {
	if p.overflow {
		return
	}
	if len(p.data) >= jsonCaptureLimit {
		p.data = nil
		p.overflow = true
		return
	}
	if !p.quoted {
		p.data = append(p.data, b)
		if b == '"' {
			p.quoted = true
			p.escaped = false
			p.elided = false
			p.start = len(p.data)
		}
		return
	}
	if !p.escaped && b == '"' {
		p.data = append(p.data, b)
		p.quoted = false
		return
	}
	if !p.elided && len(p.data)-p.start >= 1024 {
		p.data = append(p.data[:p.start], '_')
		p.elided = true
	}
	if !p.elided {
		p.data = append(p.data, b)
	}
	p.escaped = b == '\\' && !p.escaped
}

type imageJSONState uint8

const (
	imageStart imageJSONState = iota
	imageKey
	imageName
	imageLongName
	imageColon
	imageValue
	imagePassthrough
)

// A Responses event can place its outcome after its nested response. The image
// bytes stream immediately. Only the closing usage property and the following
// event fields wait for the outcome. A large suffix passes through unpriced.
type imageEnvelopeTail struct {
	wire    *bufio.Writer
	pending *imageJSONFrame
	suffix  bytes.Buffer
}

func (t *imageEnvelopeTail) Write(b []byte) (int, error) {
	if t.pending != nil {
		if len(b) <= jsonCaptureLimit-t.suffix.Len() {
			return t.suffix.Write(b)
		}
		t.release(false)
	}
	return t.wire.Write(b)
}

func (t *imageEnvelopeTail) release(knownOutcome bool) {
	if t.pending == nil {
		return
	}
	child := t.pending
	t.pending = nil
	cost := child.measuredCost()
	if !knownOutcome {
		cost = nil
	}
	child.out = t.wire
	child.writeEnd(cost)
	t.wire.Write(t.suffix.Bytes())
	t.suffix.Reset()
}

type imageJSONFrame struct {
	out                                                                           *bufio.Writer
	price                                                                         func([]byte) json.RawMessage
	state                                                                         imageJSONState
	projection                                                                    imageProjection
	key, held                                                                     []byte
	child                                                                         *imageJSONFrame
	tail                                                                          *imageEnvelopeTail
	allowChild, envelope, holdUsage, usagePassthrough, hasFields, quoted, escaped bool
	depth                                                                         int
}

func (f *imageJSONFrame) nextField() {
	if f.hasFields {
		f.out.WriteByte(',')
	}
	f.hasFields = true
}

// Process the JSON object's outer properties. Delaying its usage property
// permits pricing when a provider emits usage before the image data.
func (f *imageJSONFrame) put(b byte) {
	f.projection.put(b)
	switch f.state {
	case imageStart:
		f.out.WriteByte(b)
		if b == '{' {
			f.state = imageKey
		} else if b > ' ' {
			f.state = imagePassthrough
		}
	case imageKey:
		if b == '}' {
			f.finish()
			return
		}
		if b == ',' || b <= ' ' {
			return
		}
		f.key = append(f.key[:0], b)
		f.state = imageName
		f.escaped = false
	case imageName:
		f.key = append(f.key, b)
		if !f.escaped && b == '"' {
			key := textOf(f.key)
			f.holdUsage = key == "usage"
			f.envelope = f.allowChild && key == "response"
			if !f.holdUsage {
				f.nextField()
				f.out.Write(f.key)
			} else {
				f.held = f.held[:0]
			}
			f.state = imageColon
		} else if len(f.key) >= jsonCaptureLimit {
			f.nextField()
			f.out.Write(f.key)
			f.holdUsage = false
			f.envelope = false
			f.state = imageLongName
		}
		f.escaped = b == '\\' && !f.escaped
	case imageLongName:
		f.out.WriteByte(b)
		if !f.escaped && b == '"' {
			f.state = imageColon
		}
		f.escaped = b == '\\' && !f.escaped
	case imageColon:
		if b == ':' {
			if !f.holdUsage {
				f.out.WriteByte(b)
			}
			f.state = imageValue
			f.quoted = false
			f.escaped = false
			f.depth = 0
			f.child = nil
		}
	case imageValue:
		f.value(b)
	case imagePassthrough:
		f.out.WriteByte(b)
	}
}

func (f *imageJSONFrame) value(b byte) {
	if !f.quoted && f.depth == 0 && (b == ',' || b == '}') {
		f.state = imageKey
		if b == '}' {
			f.finish()
		}
		return
	}
	if f.envelope && b > ' ' {
		if b == '{' {
			f.child = &imageJSONFrame{out: f.out, price: f.price, tail: f.tail}
		}
		f.envelope = false
	}
	switch {
	case f.child != nil:
		f.child.put(b)
	case f.holdUsage:
		f.held = append(f.held, b)
		if len(f.held) >= jsonCaptureLimit {
			f.nextField()
			f.out.WriteString(`"usage":`)
			f.out.Write(f.held)
			f.holdUsage = false
			f.usagePassthrough = true
			f.held = nil
		}
	default:
		f.out.WriteByte(b)
	}
	if f.quoted {
		if !f.escaped && b == '"' {
			f.quoted = false
		}
		f.escaped = b == '\\' && !f.escaped
	} else {
		switch b {
		case '"':
			f.quoted = true
			f.escaped = false
		case '{', '[':
			f.depth++
		case '}', ']':
			f.depth--
		}
	}
}

func (f *imageJSONFrame) measuredCost() json.RawMessage {
	if !f.projection.overflow && f.price != nil {
		return f.price(f.projection.data)
	}
	return nil
}

func (f *imageJSONFrame) finish() {
	if f.tail != nil && !f.allowChild {
		f.out.Flush()
		f.tail.release(false)
		f.tail.pending = f
		f.state = imagePassthrough
		return
	}
	// Observe the envelope status before allowing a price on its nested usage.
	cost := f.measuredCost()
	if f.tail != nil && f.tail.pending != nil {
		f.out.Flush()
		f.tail.release(!f.projection.overflow)
	}
	f.writeEnd(cost)
}

func (f *imageJSONFrame) writeEnd(cost json.RawMessage) {
	usageBytes := f.held
	if !f.usagePassthrough && len(cost) > 0 {
		u := objectOf(bytes.TrimSpace(f.held))
		if len(f.held) == 0 {
			u = object{}
		}
		if u != nil {
			u["cost"] = cost
			u["cost_currency"] = json.RawMessage(`"USD"`)
			usageBytes, _ = json.Marshal(u)
		}
	}
	if len(usageBytes) > 0 {
		f.nextField()
		f.out.WriteString(`"usage":`)
		f.out.Write(usageBytes)
	}
	f.out.WriteByte('}')
	f.state = imagePassthrough
}

// Image SSE may contain multi-megabyte data lines. Frame the data incrementally
// and join successive data fields in the same event with JSON whitespace.
type imageEventFrame struct {
	frame            *imageJSONFrame
	tail             *imageEnvelopeTail
	out              *bufio.Writer
	price            func([]byte) json.RawMessage
	control          []byte
	prefix           int
	dataLine, lastCR bool
}

func (s *imageEventFrame) put(b byte, c *capture) {
	if b == '\r' || b == '\n' {
		s.out.WriteByte(b)
		if b == '\r' || !s.lastCR {
			if len(s.control) == 0 {
				if s.tail != nil && s.tail.pending != nil {
					s.out.Flush()
					s.tail.release(false)
				}
				s.frame = nil
				c.eventType = ""
			}
			line := string(s.control)
			if strings.TrimSpace(line) == "data: [DONE]" {
				c.terminal = true
			}
			if typ, ok := strings.CutPrefix(line, "event:"); ok {
				c.eventType = strings.TrimSpace(typ)
				switch c.eventType {
				case "error", "response.failed", "response.error":
					c.providerError = "Provider stream reported " + c.eventType
				}
			}
			s.prefix = 0
			s.dataLine = false
			s.control = s.control[:0]
		}
		s.lastCR = b == '\r'
		return
	}
	s.lastCR = false
	if len(s.control) < 128 {
		s.control = append(s.control, b)
	}
	if s.dataLine {
		s.frame.put(b)
		return
	}
	s.out.WriteByte(b)
	const prefix = "data:"
	if s.prefix < 0 || b != prefix[s.prefix] {
		s.prefix = -1
		return
	}
	s.prefix++
	if s.prefix == len(prefix) {
		if s.frame == nil {
			s.frame = &imageJSONFrame{out: s.out, price: s.price, allowChild: true, tail: s.tail}
		} else {
			s.frame.put(' ')
		}
		s.dataLine = true
	}
}

type imageStreamDestination struct{ dst *streamWriter }

func (w imageStreamDestination) Write(b []byte) (int, error) {
	w.dst.write(b, false)
	return len(b), nil
}

func (g *Gateway) relayImages(ctx context.Context, d deployment, c *capture, t *timing, rd *upstreamReader, src io.Reader, w io.Writer, dst *streamWriter) error {
	wire := bufio.NewWriterSize(w, chunkBytes)
	out := wire
	tail := imageEnvelopeTail{wire: wire}
	if dst != nil {
		out = bufio.NewWriterSize(&tail, chunkBytes)
	}
	price := func(raw []byte) json.RawMessage {
		doc := objectOf(bytes.TrimSpace(raw))
		if doc == nil {
			return nil
		}
		if nested := objectOf(doc["response"]); nested != nil {
			c.event(doc, nested, textOf(doc["type"]))
			return nil
		}
		priced := g.observe(ctx, d, c, raw, t, rd.last)
		if bytes.Equal(raw, priced) {
			return nil
		}
		return objectOf(objectOf(priced)["usage"])["cost"]
	}
	frame := imageJSONFrame{out: out, price: price}
	sse := imageEventFrame{out: out, price: price, tail: &tail}
	buf := make([]byte, chunkBytes)
	for {
		n, err := src.Read(buf)
		for _, b := range buf[:n] {
			if dst != nil {
				sse.put(b, c)
			} else {
				frame.put(b)
			}
		}
		if writeErr := out.Flush(); writeErr != nil {
			return writeErr
		}
		if dst != nil {
			if err != nil {
				tail.release(false)
			}
			if writeErr := wire.Flush(); writeErr != nil {
				return writeErr
			}
			dst.write(nil, true)
			// The enclosing event can still turn measured child usage into a provider failure.
			if (c.final || c.terminal) && (sse.frame == nil || sse.frame.state == imagePassthrough) {
				if dst.drainComplete != nil {
					dst.drainComplete.Store(true)
				}
				if dst.detached || (dst.client != nil && dst.client.Err() != nil) {
					return nil
				}
			}
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
	}
}
