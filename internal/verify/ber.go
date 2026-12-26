package verify

import (
	"bytes"
	"errors"
	"fmt"
)

const maxBERDepth = 64

type berNode struct {
	tagBytes    []byte
	constructed bool
	primitive   []byte
	children    []berNode
}

func (n berNode) encodeDER(out *bytes.Buffer) error {
	if !n.constructed {
		out.Write(n.tagBytes)
		writeDERLength(out, len(n.primitive))
		out.Write(n.primitive)
		return nil
	}
	var inner bytes.Buffer
	for _, ch := range n.children {
		if err := ch.encodeDER(&inner); err != nil {
			return err
		}
	}
	out.Write(n.tagBytes)
	writeDERLength(out, inner.Len())
	out.Write(inner.Bytes())
	return nil
}

func writeDERLength(out *bytes.Buffer, length int) {
	if length < 0x80 {
		out.WriteByte(byte(length))
		return
	}
	var buf [8]byte
	n := 0
	for v := length; v > 0; v >>= 8 {
		buf[len(buf)-1-n] = byte(v & 0xff)
		n++
	}
	out.WriteByte(byte(0x80 | n))
	out.Write(buf[len(buf)-n:])
}

// berToDER 将 ASN.1 BER（包括不定长 0x80...0x00 0x00 与非规范长度编码）规范化为标准 DER，
// 避免 encoding/asn1 解析 OpenSSL/BouncyCastle 生成的 BER CMS 签名失败。
func berToDER(ber []byte) ([]byte, error) {
	if len(ber) == 0 {
		return nil, errors.New("empty BER input")
	}
	node, _, err := readBERNode(ber, 0, 0)
	if err != nil {
		return nil, err
	}
	var out bytes.Buffer
	out.Grow(len(ber))
	if err := node.encodeDER(&out); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

func readBERNode(data []byte, offset, depth int) (berNode, int, error) {
	if depth > maxBERDepth {
		return berNode{}, 0, errors.New("BER nesting depth exceeded")
	}
	if offset >= len(data) {
		return berNode{}, 0, errors.New("unexpected EOF reading BER tag")
	}
	tagStart := offset
	first := data[offset]
	constructed := (first & 0x20) != 0
	offset++
	if (first & 0x1f) == 0x1f {
		for {
			if offset >= len(data) {
				return berNode{}, 0, errors.New("truncated high-tag-number BER tag")
			}
			b := data[offset]
			offset++
			if (b & 0x80) == 0 {
				break
			}
			if offset-tagStart > 8 {
				return berNode{}, 0, errors.New("BER tag too long")
			}
		}
	}
	tagBytes := data[tagStart:offset]

	if offset >= len(data) {
		return berNode{}, 0, errors.New("unexpected EOF reading BER length")
	}
	lenByte := data[offset]
	offset++

	if lenByte == 0x80 {
		if !constructed {
			return berNode{}, 0, errors.New("indefinite length on primitive BER node")
		}
		var children []berNode
		for {
			if offset+1 >= len(data) {
				return berNode{}, 0, errors.New("unterminated indefinite-length BER node")
			}
			if data[offset] == 0x00 && data[offset+1] == 0x00 {
				offset += 2
				break
			}
			ch, nextOff, err := readBERNode(data, offset, depth+1)
			if err != nil {
				return berNode{}, 0, err
			}
			children = append(children, ch)
			offset = nextOff
		}
		return berNode{tagBytes: tagBytes, constructed: true, children: children}, offset, nil
	}

	var contentLen int
	if (lenByte & 0x80) == 0 {
		contentLen = int(lenByte)
	} else {
		numOctets := int(lenByte & 0x7f)
		if numOctets == 0 || numOctets > 4 || offset+numOctets > len(data) {
			return berNode{}, 0, fmt.Errorf("invalid BER length octets: %d", numOctets)
		}
		for i := 0; i < numOctets; i++ {
			contentLen = (contentLen << 8) | int(data[offset+i])
		}
		offset += numOctets
	}

	if contentLen < 0 || offset+contentLen > len(data) {
		return berNode{}, 0, errors.New("BER content length exceeds input")
	}
	end := offset + contentLen

	if !constructed {
		return berNode{
			tagBytes:    tagBytes,
			constructed: false,
			primitive:   data[offset:end],
		}, end, nil
	}

	var children []berNode
	cur := offset
	for cur < end {
		ch, nextOff, err := readBERNode(data, cur, depth+1)
		if err != nil {
			return berNode{}, 0, err
		}
		if nextOff > end {
			return berNode{}, 0, errors.New("BER child exceeds parent boundary")
		}
		children = append(children, ch)
		cur = nextOff
	}
	return berNode{tagBytes: tagBytes, constructed: true, children: children}, end, nil
}
