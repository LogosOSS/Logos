package main

import "encoding/json"

const projectedJSONKeyLimit = 128

// billingJSONProjection retains only the small response fields needed by
// observe while the original JSON is streamed unchanged to the caller.
type billingJSONProjection struct {
	root, response             object
	depth, responseDepth       int
	started, complete, invalid bool
	inString, escaped          bool
	stringValue                []byte
	stringOverflow, afterValue bool
	pendingKey                 string
	pendingDepth               int
	expectingValue             bool
	capture                    *projectedJSONValue
}

type projectedJSONValue struct {
	name              string
	nested            bool
	data              []byte
	overflow          bool
	depth             int
	inString, escaped bool
	scalar            bool
}

func projectionField(name string) bool {
	switch name {
	case "usage", "usageMetadata", "service_tier", "type", "status", "error", "duration":
		return true
	}
	return false
}

func projectionFieldLimit(name string) int {
	if name == "usage" || name == "usageMetadata" {
		return jsonCaptureLimit
	}
	return 4096
}

func newProjectedJSONValue(name string, nested bool, first byte) *projectedJSONValue {
	v := &projectedJSONValue{name: name, nested: nested}
	switch first {
	case '{', '[':
		v.depth = 1
	case '"':
		v.inString = true
	default:
		v.scalar = true
	}
	v.append(first)
	return v
}

func (v *projectedJSONValue) append(b byte) {
	if v.overflow {
		return
	}
	if len(v.data) >= projectionFieldLimit(v.name) {
		v.data = nil
		v.overflow = true
		return
	}
	v.data = append(v.data, b)
}

// put returns whether the selected value is complete and whether the current
// byte is its parent's delimiter and must be processed again by the envelope.
func (v *projectedJSONValue) put(b byte) (bool, bool) {
	if v.inString {
		v.append(b)
		if !v.escaped && b == '"' {
			v.inString = false
			if v.depth == 0 {
				return true, false
			}
		}
		v.escaped = b == '\\' && !v.escaped
		return false, false
	}
	if v.scalar && (jsonWhitespace(b) || b == ',' || b == '}' || b == ']') {
		return true, true
	}
	v.append(b)
	switch b {
	case '"':
		v.inString = true
		v.escaped = false
	case '{', '[':
		v.depth++
	case '}', ']':
		v.depth--
		if v.depth == 0 {
			return true, false
		}
	}
	return false, false
}

func jsonWhitespace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\r' || b == '\n'
}

func (p *billingJSONProjection) Write(data []byte) (int, error) {
	for _, b := range data {
		p.put(b)
	}
	return len(data), nil
}

func (p *billingJSONProjection) put(b byte) {
	if p.capture != nil {
		if complete, replay := p.capture.put(b); complete {
			p.finishCapture()
			if replay {
				p.putEnvelope(b)
			}
		}
		return
	}
	p.putEnvelope(b)
}

func (p *billingJSONProjection) putEnvelope(b byte) {
	if p.complete {
		if !jsonWhitespace(b) {
			p.invalid = true
		}
		return
	}
	if !p.started {
		if jsonWhitespace(b) {
			return
		}
		if b != '{' {
			p.invalid = true
			return
		}
		p.started = true
		p.depth = 1
		return
	}
	if p.inString {
		if len(p.stringValue) < projectedJSONKeyLimit {
			p.stringValue = append(p.stringValue, b)
		} else {
			p.stringOverflow = true
		}
		if !p.escaped && b == '"' {
			p.inString = false
			p.afterValue = true
			p.stringValue = p.stringValue[:len(p.stringValue)-1]
		}
		p.escaped = b == '\\' && !p.escaped
		return
	}
	if p.afterValue {
		if jsonWhitespace(b) {
			return
		}
		p.afterValue = false
		if b == ':' {
			if !p.stringOverflow {
				quoted := make([]byte, 0, len(p.stringValue)+2)
				quoted = append(quoted, '"')
				quoted = append(quoted, p.stringValue...)
				quoted = append(quoted, '"')
				if json.Unmarshal(quoted, &p.pendingKey) != nil {
					p.pendingKey = ""
				}
			} else {
				p.pendingKey = ""
			}
			p.pendingDepth = p.depth
			p.expectingValue = true
			return
		}
	}
	if p.expectingValue {
		if jsonWhitespace(b) {
			return
		}
		key, keyDepth := p.pendingKey, p.pendingDepth
		p.pendingKey = ""
		p.expectingValue = false
		rootField := keyDepth == 1
		nestedField := p.responseDepth != 0 && keyDepth == p.responseDepth
		if projectionField(key) && (rootField || nestedField) {
			p.capture = newProjectedJSONValue(key, nestedField, b)
			return
		}
		if rootField && key == "response" && b == '{' {
			p.depth++
			p.responseDepth = p.depth
			return
		}
	}
	switch b {
	case '"':
		p.inString = true
		p.escaped = false
		p.stringValue = p.stringValue[:0]
		p.stringOverflow = false
	case '{', '[':
		p.depth++
	case '}', ']':
		if p.depth <= 0 {
			p.invalid = true
			return
		}
		if b == '}' && p.depth == p.responseDepth {
			p.responseDepth = 0
		}
		p.depth--
		if p.depth == 0 {
			if b != '}' {
				p.invalid = true
			}
			p.complete = true
		}
	}
}

func (p *billingJSONProjection) finishCapture() {
	v := p.capture
	p.capture = nil
	target := p.root
	if v.nested {
		target = p.response
	}
	if target != nil {
		delete(target, v.name)
	}
	if v.overflow || !json.Valid(v.data) {
		return
	}
	if target == nil {
		target = object{}
		if v.nested {
			p.response = target
		} else {
			p.root = target
		}
	}
	target[v.name] = append(json.RawMessage(nil), v.data...)
}

func (p *billingJSONProjection) projected() []byte {
	if p.invalid || !p.complete || p.depth != 0 || p.capture != nil || p.inString || p.expectingValue {
		return nil
	}
	doc := object{}
	for name, value := range p.root {
		doc[name] = value
	}
	if len(p.response) > 0 {
		doc["response"], _ = json.Marshal(p.response)
	}
	if len(doc) == 0 {
		return nil
	}
	raw, _ := json.Marshal(doc)
	return raw
}
