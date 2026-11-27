//go:build !linux

package main

import "errors"

func readLocalPassword(string, int) ([]byte, error) {
	return nil, errors.New("local bootstrap requires Linux file ownership and permissions")
}
