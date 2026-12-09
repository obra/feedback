//go:build deps

package model

import (
	_ "github.com/gorilla/websocket"
	_ "golang.org/x/crypto/bcrypt"
	_ "golang.org/x/term"
	_ "modernc.org/sqlite"
)
