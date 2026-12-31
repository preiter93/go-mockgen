package example

import "context"

type User struct {
	ID string
}

//mock:generate
type UserClient interface {
	GetUser(ctx context.Context, id string) (*User, error)
}
