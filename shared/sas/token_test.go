package sas

import (
	"bytes"
	"crypto/ecdh"
	"encoding/hex"
	"testing"
)

// Fixed test vector. Other implementations of the token proof (the wh client
// library) copy these constants to prove they are compatible.
//
// Inputs:
//   - client X25519 private key: 32 bytes of 0x01
//   - server X25519 private key: 32 bytes of 0x02
//   - token:     vecToken
//   - client id: vecClientID
//   - Na:        32 bytes of 0x0a
const (
	vecToken    = "whpt_test-vector-token"
	vecClientID = "example-client"

	// PKa and PKb are the X25519 public keys of the private keys above.
	vecPKa = "a4e09292b651c278b9772c569f5fa9bb13d906b46ab68c9df9dc2b4409f8a209"
	vecPKb = "ce8d3ad1ccb633ec7b70c17814a5c76ecd029685050d344745ba05870e587d59"

	// K = TokenKey(...), identical from either side.
	vecKey = "76f33d6e4403eaf00826e71e743c63f5b15c032d96b3f827eac9251a18bce9ba"
	// T = TokenTranscript(PKa, PKb, client id, Na).
	vecTranscript = "bac8fcf7f36158d4ddc67428884122d46494c27436dc359eef2a5406a994259c"
	// Proofs over T.
	vecClientProof = "43a7c1231ca65f68007352190c39f4849f18684fb43da0e1805b47fe8ccb9bbc"
	vecServerProof = "b04e453dfa58a1874aaf77ab5c9bbf7432e2b178cc1e954ca345b650e9e890c6"
)

func vecKeys(t *testing.T) (client, server *ecdh.PrivateKey) {
	t.Helper()
	client, err := curve().NewPrivateKey(bytes.Repeat([]byte{0x01}, 32))
	if err != nil {
		t.Fatal(err)
	}
	server, err = curve().NewPrivateKey(bytes.Repeat([]byte{0x02}, 32))
	if err != nil {
		t.Fatal(err)
	}
	return client, server
}

func TestTokenVector(t *testing.T) {
	client, server := vecKeys(t)
	pka, pkb := client.PublicKey().Bytes(), server.PublicKey().Bytes()
	na := bytes.Repeat([]byte{0x0a}, 32)

	if got := hex.EncodeToString(pka); got != vecPKa {
		t.Errorf("PKa = %s, want %s", got, vecPKa)
	}
	if got := hex.EncodeToString(pkb); got != vecPKb {
		t.Errorf("PKb = %s, want %s", got, vecPKb)
	}

	kc, err := TokenKey(client, server.PublicKey(), vecToken)
	if err != nil {
		t.Fatal(err)
	}
	ks, err := TokenKey(server, client.PublicKey(), vecToken)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(kc, ks) {
		t.Fatal("client and server derived different keys")
	}
	if got := hex.EncodeToString(kc); got != vecKey {
		t.Errorf("K = %s, want %s", got, vecKey)
	}

	tr := TokenTranscript(pka, pkb, vecClientID, na)
	if got := hex.EncodeToString(tr); got != vecTranscript {
		t.Errorf("T = %s, want %s", got, vecTranscript)
	}
	if got := hex.EncodeToString(TokenProof(kc, RoleClient, tr)); got != vecClientProof {
		t.Errorf("client proof = %s, want %s", got, vecClientProof)
	}
	if got := hex.EncodeToString(TokenProof(kc, RoleServer, tr)); got != vecServerProof {
		t.Errorf("server proof = %s, want %s", got, vecServerProof)
	}
}

func TestTokenProofVerify(t *testing.T) {
	client, server := vecKeys(t)
	pka, pkb := client.PublicKey().Bytes(), server.PublicKey().Bytes()
	na := bytes.Repeat([]byte{0x0a}, 32)
	tr := TokenTranscript(pka, pkb, vecClientID, na)

	kc, _ := TokenKey(client, server.PublicKey(), vecToken)
	ks, _ := TokenKey(server, client.PublicKey(), vecToken)
	proof := TokenProof(kc, RoleClient, tr)
	if !VerifyTokenProof(ks, RoleClient, tr, proof) {
		t.Fatal("valid proof rejected")
	}
	if VerifyTokenProof(ks, RoleServer, tr, proof) {
		t.Error("client proof accepted as server proof")
	}

	// A different token gives a different key and the proof fails.
	kw, _ := TokenKey(server, client.PublicKey(), "whpt_other")
	if VerifyTokenProof(kw, RoleClient, tr, proof) {
		t.Error("proof accepted under the wrong token")
	}

	// A different transcript fails.
	tr2 := TokenTranscript(pka, pkb, "other-client", na)
	if VerifyTokenProof(ks, RoleClient, tr2, proof) {
		t.Error("proof accepted for a different transcript")
	}
	if VerifyTokenProof(ks, RoleClient, tr, proof[:10]) {
		t.Error("truncated proof accepted")
	}
}
