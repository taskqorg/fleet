package main

import (
	"sync"
)

var lawTemplate struct {
	once      sync.Once
	name, err string
	sock, bin string
	port      int
}
