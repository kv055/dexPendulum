//go:build !tradesim

package main

func init() { configureServer() }
func main() { runServer() }
