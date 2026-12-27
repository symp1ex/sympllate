package wordbatch

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"strings"
	"unicode/utf16"
	"unicode/utf8"

	"golang.org/x/text/encoding"
	"golang.org/x/text/encoding/charmap"
	textunicode "golang.org/x/text/encoding/unicode"
	"golang.org/x/text/transform"
)

const (
	utf8BOM    = "\xef\xbb\xbf"
	utf16LEBOM = "\xff\xfe"
	utf16BEBOM = "\xfe\xff"
)

type txtEncoding struct {
	name string
	bom  string
}

func txtCodec(name string) encoding.Encoding {
	switch name {
	case "utf-16le":
		return textunicode.UTF16(textunicode.LittleEndian, textunicode.IgnoreBOM)
	case "utf-16be":
		return textunicode.UTF16(textunicode.BigEndian, textunicode.IgnoreBOM)
	case "windows-1251":
		return charmap.Windows1251
	case "windows-1252":
		return charmap.Windows1252
	case "cp866":
		return charmap.CodePage866
	case "koi8-r":
		return charmap.KOI8R
	default:
		return nil
	}
}

func decodeTXT(ctx context.Context, data []byte, selected string) (string, txtEncoding, error) {
	var detected txtEncoding
	switch {
	case bytes.HasPrefix(data, []byte(utf8BOM)):
		detected = txtEncoding{"utf-8", utf8BOM}
	case bytes.HasPrefix(data, []byte(utf16LEBOM)):
		detected = txtEncoding{"utf-16le", utf16LEBOM}
	case bytes.HasPrefix(data, []byte(utf16BEBOM)):
		detected = txtEncoding{"utf-16be", utf16BEBOM}
	}
	auto := selected == "" || selected == "auto"
	if detected.bom != "" {
		if !auto && selected != detected.name {
			return "", txtEncoding{}, errors.New("the selected TXT encoding conflicts with the file's byte-order mark (BOM)")
		}
		data = data[len(detected.bom):]
	} else if auto {
		// A NUL is common in BOM-less UTF-16 even when those bytes pass UTF-8 validation.
		if !utf8.Valid(data) || bytes.IndexByte(data, 0) >= 0 {
			return "", txtEncoding{}, errors.New("cannot detect the TXT encoding; choose TXT encoding explicitly")
		}
		return string(data), txtEncoding{name: "utf-8"}, ctx.Err()
	} else {
		detected.name = selected
	}

	var text string
	var err error
	switch detected.name {
	case "utf-8":
		if !utf8.Valid(data) {
			return "", detected, errors.New("invalid UTF-8 data in the TXT file")
		}
		text = string(data)
	case "utf-16le":
		text, err = decodeTXTUTF16(ctx, data, binary.LittleEndian)
	case "utf-16be":
		text, err = decodeTXTUTF16(ctx, data, binary.BigEndian)
	default:
		codec := txtCodec(detected.name)
		if codec == nil {
			return "", detected, errors.New("select a supported TXT encoding")
		}
		decoded, decodeErr := io.ReadAll(transform.NewReader(contextReader{ctx, bytes.NewReader(data)}, codec.NewDecoder()))
		if ctx.Err() != nil {
			return "", detected, ctx.Err()
		}
		if decodeErr != nil || bytes.ContainsRune(decoded, utf8.RuneError) {
			return "", detected, errors.New("invalid byte sequence for the selected TXT encoding")
		}
		text = string(decoded)
	}
	if err != nil {
		return "", detected, err
	}
	return text, detected, ctx.Err()
}

func decodeTXTUTF16(ctx context.Context, data []byte, order binary.ByteOrder) (string, error) {
	invalid := errors.New("invalid UTF-16 data in the TXT file")
	if len(data)%2 != 0 {
		return "", invalid
	}
	var text strings.Builder
	for i := 0; i < len(data); i += 2 {
		if i%32768 == 0 && ctx.Err() != nil {
			return "", ctx.Err()
		}
		r := rune(order.Uint16(data[i:]))
		if utf16.IsSurrogate(r) {
			i += 2
			if i == len(data) {
				return "", invalid
			}
			r = utf16.DecodeRune(r, rune(order.Uint16(data[i:])))
			if r == utf8.RuneError {
				return "", invalid
			}
		}
		text.WriteRune(r)
	}
	return text.String(), ctx.Err()
}

func encodeTXT(ctx context.Context, text string, source txtEncoding) ([]byte, bool, error) {
	var input io.Reader = contextReader{ctx, strings.NewReader(text)}
	codec := txtCodec(source.name)
	if codec != nil {
		input = transform.NewReader(input, codec.NewEncoder())
	}
	input = io.MultiReader(strings.NewReader(source.bom), input)
	data, err := io.ReadAll(io.LimitReader(input, maxTXTBytes+1))
	if ctx.Err() != nil {
		return nil, false, ctx.Err()
	}
	fallback := false
	if err != nil {
		// The legacy encoder's only failure for valid UTF-8 is an unrepresentable rune.
		if _, legacy := codec.(*charmap.Charmap); !legacy {
			return nil, false, errors.New("cannot encode translated TXT")
		}
		if len(text) > maxTXTBytes {
			return nil, false, errTXTOutputLimit
		}
		data, fallback = []byte(text), true
	}
	if len(data) > maxTXTBytes {
		return nil, false, errTXTOutputLimit
	}
	return data, fallback, nil
}
