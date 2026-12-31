//go:build !linux && !darwin

package guestvm

import "context"

func processWithUUID(context.Context, string) (bool, error) { return false, errVisibility }
