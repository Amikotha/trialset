package openai

import (
	"regexp"
)

var identifier = regexp.MustCompile(`^[a-zA-Z0-9_./:-]{1,256}$`)
