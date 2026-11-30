package base62

import "errors"

const Alphabet = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"

const base = 62

// maxCodeLen is the longest encoding of an int64 (2^63-1 is 11 digits).
const maxCodeLen = 11

var index [256]int8

func init() {
	for i := range index {
		index[i] = -1
	}
	for i := 0; i < len(Alphabet); i++ {
		index[Alphabet[i]] = int8(i)
	}
}

var (
	ErrInvalid  = errors.New("invalid base62 code")
	ErrOverflow = errors.New("base62 value overflows int64")
)

// Encode converts a positive counter id into its base62 code
// id must be > 0; the database sequence starts at 1
func EncodeBase62(id int64) (string, error) {
	if id <= 0 {
		return "", ErrInvalid
	}

	var buf [maxCodeLen]byte
	i := len(buf)
	for id > 0 {
		i--
		buf[i] = Alphabet[id%base]
		id /= base
	}
	return string(buf[i:]), nil
}

// Decode converts a short code back into the counter id
func DecodeBase62(code string) (int64, error) {
	if code == "" || len(code) > maxCodeLen {
		return 0, ErrInvalid
	}

	var id int64
	for i := 0; i < len(code); i++ {
		digit := index[code[i]]
		if digit < 0 {
			return 0, ErrInvalid
		}
		if id > (1<<63-1-int64(digit))/base {
			return 0, ErrOverflow
		}
		id = id*base + int64(digit)
	}
	if id <= 0 {
		return 0, ErrInvalid
	}
	return id, nil
}
