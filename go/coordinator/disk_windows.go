package main

import "errors"

func diskFree(string) (free, total float64, err error) {
	return 0, 0, errors.New("not read on Windows")
}
