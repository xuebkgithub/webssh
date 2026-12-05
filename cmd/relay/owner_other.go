//go:build !unix

package main

func becomeOwner(string) error { return nil }
