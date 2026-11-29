package session

import (
	"context"
	"errors"
)

// mappedCaller passes every message on to c with its paths taken through out,
// and returns every answer with its paths taken through back.
type mappedCaller struct {
	c         Caller
	out, back func(Path) Path
}

// mappedError is an error the other side answered with that names paths,
// such as in its data: it crosses back mapped, as an answer does.
type mappedError interface {
	error
	Mapped(path func(Path) Path) error
}

func (m mappedCaller) Call(ctx context.Context, msg Message, returned func(Message, error)) error {
	return m.c.Call(ctx, msg.Mapped(m.out), func(answer Message, err error) {
		if e, ok := errors.AsType[mappedError](err); ok {
			err = e.Mapped(m.back)
		}
		if err != nil {
			returned(nil, err)
			return
		}
		returned(answer.Mapped(m.back), nil)
	})
}

func (m mappedCaller) Notify(msg Message) error { return m.c.Notify(msg.Mapped(m.out)) }

// answer answers in with what a call returned; a notification has no answer.
func answer(in Inbound, msg Message, err error) error {
	if in.Answer == nil {
		return nil
	}
	return respond(in.Answer, msg, err)
}

// respond answers with what a call returned: its answer, or its error.
func respond(a Answer, msg Message, err error) error {
	if err != nil {
		return a.Fail(err)
	}
	return a.Return(msg)
}
