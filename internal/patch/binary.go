package patch

import (
	"bufio"
	"bytes"
	"compress/zlib"
	"encoding/binary"
	"errors"
	"io"
	"strconv"
	"strings"
)

var errBinary = errors.New("a binary file of the patch cannot be read")

// binaryBytes returns the memory that git would take for the binary files of a patch, before git
// takes it: a small patch can say that it has gigabytes. After the line "GIT binary patch" come the
// new content and then the old one, each one whole (literal) or as a delta on the other.
func binaryBytes(patch []byte) (int, error) {
	const marker = "GIT binary patch\n"
	total := 0
	for {
		i := bytes.Index(patch, []byte(marker))
		if i < 0 {
			return total, nil
		}
		lineStart := i == 0 || patch[i-1] == '\n'
		patch = patch[i+len(marker):]
		if !lineStart {
			continue
		}
		for n := range 2 {
			size, rest, err := binaryHunk(patch)
			if errors.Is(err, errNoHunk) && n == 1 {
				break // the old content can be missing
			}
			if err != nil {
				return 0, errBinary
			}
			// Whatever follows is added to a total that is still far from overflowing.
			if total += size; total > maxContentBytes {
				return total, nil
			}
			patch = rest
		}
	}
}

var errNoHunk = errors.New("it is not a binary hunk")

// binaryHunk reads one: "literal <size>" or "delta <size>", lines in base 85, and an empty line.
func binaryHunk(patch []byte) (size int, rest []byte, err error) {
	head, rest, _ := bytes.Cut(patch, []byte{'\n'})
	kind, text, _ := strings.Cut(string(head), " ")
	if kind != "literal" && kind != "delta" {
		return 0, nil, errNoHunk
	}
	n, err := strconv.ParseUint(text, 10, 31)
	if err != nil {
		return 0, nil, errBinary
	}
	size = int(n) // #nosec G115 -- 31 bits
	var data []byte
	for {
		line, after, ok := bytes.Cut(rest, []byte{'\n'})
		if !ok {
			return 0, nil, errBinary
		}
		rest = after
		if len(line) == 0 {
			break
		}
		if data, err = decode85(data, line); err != nil {
			return 0, nil, err
		}
	}
	if kind == "delta" {
		// It starts with the sizes of what it applies on and of what it leaves.
		z, err := zlib.NewReader(bytes.NewReader(data))
		if err != nil {
			return 0, nil, errBinary
		}
		start := bufio.NewReader(io.LimitReader(z, 2*binary.MaxVarintLen64))
		_, err = binary.ReadUvarint(start)
		result, err2 := binary.ReadUvarint(start)
		if err != nil || err2 != nil {
			return 0, nil, errBinary
		}
		size += int(min(result, maxContentBytes+1)) // #nosec G115 -- small
	}
	return size, rest, nil
}

const alphabet85 = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz!#$%&()*+-;<=>?@^_`{|}~"

// decode85 adds to out a line as git writes it: its length, and four bytes in each five characters.
func decode85(out, line []byte) ([]byte, error) {
	length := 0
	switch c := line[0]; {
	case c >= 'A' && c <= 'Z':
		length = int(c-'A') + 1
	case c >= 'a' && c <= 'z':
		length = int(c-'a') + 27
	}
	digits := line[1:]
	if length == 0 || len(digits) != (length+3)/4*5 {
		return nil, errBinary
	}
	var decoded []byte
	for ; len(digits) > 0; digits = digits[5:] {
		value := uint64(0)
		for _, c := range digits[:5] {
			digit := strings.IndexByte(alphabet85, c)
			if digit < 0 {
				return nil, errBinary
			}
			value = value*85 + uint64(digit) // #nosec G115 -- 0 to 84
		}
		if value > 0xffffffff {
			return nil, errBinary
		}
		decoded = binary.BigEndian.AppendUint32(decoded, uint32(value)) // #nosec G115 -- checked
	}
	return append(out, decoded[:length]...), nil
}
