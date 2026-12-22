package defaults

const ExactJobSegmentForm = "use only ASCII letters, digits, '.', '_', '-', or '~'; '.' and '..' are not allowed"

func IsExactJobSegment(id string) bool {
	if id == "" || id == "." || id == ".." {
		return false
	}
	for _, char := range id {
		switch {
		case 'A' <= char && char <= 'Z', 'a' <= char && char <= 'z', '0' <= char && char <= '9',
			char == '.', char == '_', char == '-', char == '~':
		default:
			return false
		}
	}
	return true
}
