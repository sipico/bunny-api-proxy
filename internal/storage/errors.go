package storage

import "errors"

var (
	// ErrDuplicate is returned when attempting to create a resource that already exists.
	ErrDuplicate = errors.New("resource already exists")

	// ErrNotFound is returned when a requested resource does not exist.
	ErrNotFound = errors.New("resource not found")

	// ErrLastAdmin is returned when attempting to delete the last admin token.
	ErrLastAdmin = errors.New("cannot delete the last admin token")

	// ErrAdminExists is returned when attempting to create the first admin
	// token while there is one.
	ErrAdminExists = errors.New("an admin token already exists")

	// ErrActorGone is returned when the admin token that asks for a change no
	// longer exists, see ByAdmin.
	ErrActorGone = errors.New("the admin token that asked for this change no longer exists")
)
