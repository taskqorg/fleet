// Stands in for a server that a project's read grant reaches: an SSH server that accepts one key and forwards every
// connection to one Unix socket, as the grant's forwarding to the server's PostgreSQL does. Built from the go module
// (tests/trial/grant.ts). Arguments: the authorized public key file and the socket; it prints its address and host key.
package main

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"

	"golang.org/x/crypto/ssh"
)

func main() {
	text, err := os.ReadFile(os.Args[1])
	check(err)
	key, _, _, _, err := ssh.ParseAuthorizedKey(text)
	check(err)
	_, private, err := ed25519.GenerateKey(rand.Reader)
	check(err)
	signer, err := ssh.NewSignerFromKey(private)
	check(err)
	config := &ssh.ServerConfig{PublicKeyCallback: func(_ ssh.ConnMetadata, k ssh.PublicKey) (*ssh.Permissions, error) {
		if !bytes.Equal(k.Marshal(), key.Marshal()) {
			return nil, errors.New("unknown key")
		}
		return nil, nil
	}}
	config.AddHostKey(signer)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	check(err)
	fmt.Printf("%s %s", l.Addr(), ssh.MarshalAuthorizedKey(signer.PublicKey()))
	for {
		c, err := l.Accept()
		check(err)
		go serve(c, config, os.Args[2])
	}
}

func serve(c net.Conn, config *ssh.ServerConfig, socket string) {
	_, channels, requests, err := ssh.NewServerConn(c, config)
	if err != nil {
		return
	}
	go ssh.DiscardRequests(requests)
	for n := range channels {
		up, err := net.Dial("unix", socket)
		if err != nil {
			_ = n.Reject(ssh.ConnectionFailed, "no database")
			continue
		}
		ch, requests, err := n.Accept()
		if err != nil {
			continue
		}
		go ssh.DiscardRequests(requests)
		go func() { _, _ = io.Copy(up, ch); up.Close() }()
		go func() { _, _ = io.Copy(ch, up); ch.Close() }()
	}
}

func check(err error) {
	if err != nil {
		log.Fatal(err)
	}
}
