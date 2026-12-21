package gateway

// The limits of the fields a client writes. They are the same in every implementation of this API (see CLAUDE.md),
// and are checked here, at the edge, before any service is called. Struct tags cannot name constants, so the request
// types repeat these numbers in their minLength, maxLength and maximum tags: keep the two in step.
//
//   - a user's name: 1 to 100 characters
//   - an email: at most 254 characters (the longest address SMTP delivers)
//   - a password: 8 characters to 72 bytes (bcrypt reads no more, and a longer one is refused rather than cut short)
//   - an age: 0 to 150
//   - a post's title: 1 to 200 characters; its body: at most 20,000 characters
//   - a comment: 1 to 2,000 characters
//   - a search: 1 to 200 characters
const (
	MaxNameLength    = 100
	MaxEmailLength   = 254
	MaxPasswordBytes = 72
	MaxAge           = 150
	MaxTitleLength   = 200
	MaxBodyLength    = 20000
	MaxCommentLength = 2000
	MaxSearchLength  = 200
)
