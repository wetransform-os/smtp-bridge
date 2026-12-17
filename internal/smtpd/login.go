package smtpd

import "github.com/emersion/go-sasl"

// loginMech is the LOGIN mechanism name.
const loginMech = "LOGIN"

// loginServer is a server for the obsolete but widespread LOGIN mechanism
// (draft-murchison-sasl-login), which go-sasl ships only as a client. It
// prompts "Username:" and "Password:"; a username sent as the initial
// response skips the first prompt.
type loginServer struct {
	authenticate func(username, password string) error
	step         int
	username     string
}

func newLoginServer(authenticate func(username, password string) error) sasl.Server {
	return &loginServer{authenticate: authenticate}
}

func (l *loginServer) Next(response []byte) (challenge []byte, done bool, err error) {
	switch l.step {
	case 0:
		if response == nil {
			l.step = 1
			return []byte("Username:"), false, nil
		}
		l.username = string(response)
		l.step = 2
		return []byte("Password:"), false, nil
	case 1:
		l.username = string(response)
		l.step = 2
		return []byte("Password:"), false, nil
	case 2:
		l.step = 3
		return nil, true, l.authenticate(l.username, string(response))
	default:
		return nil, false, sasl.ErrUnexpectedClientResponse
	}
}
