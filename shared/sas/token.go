package sas

import (
	"crypto/ecdh"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/sha256"
	"errors"
)

// Token pairing replaces the SAS comparison with proof of a shared install
// token. After the key exchange the client sends
// TokenProof(K, RoleClient, T) with its nonce, and the server answers with
// TokenProof(K, RoleServer, T) once it accepts. The token is never sent.
const (
	// RoleClient and RoleServer are the proof roles, so a proof from one side
	// cannot be replayed as the other.
	RoleClient = "client"
	RoleServer = "server"

	// TokenKeySize is the length of the token proof key in bytes.
	TokenKeySize = 32

	labelToken = "woodhouse pair token v1"
)

// sharedSecret returns the X25519 shared secret, refusing an all-zero result.
func sharedSecret(priv *ecdh.PrivateKey, peer *ecdh.PublicKey) ([]byte, error) {
	shared, err := priv.ECDH(peer)
	if err != nil {
		return nil, err
	}
	if isZero(shared) {
		return nil, errors.New("sas: degenerate shared secret")
	}
	return shared, nil
}

// TokenKey returns K = HKDF-SHA256(ikm = ECDH shared secret, salt = token,
// info = "woodhouse pair token v1"), TokenKeySize bytes. Both parties call it
// with their own private key and the peer's public key, and obtain the same K
// only if they hold the same token.
func TokenKey(priv *ecdh.PrivateKey, peer *ecdh.PublicKey, token string) ([]byte, error) {
	shared, err := sharedSecret(priv, peer)
	if err != nil {
		return nil, err
	}
	return hkdf.Key(sha256.New, shared, []byte(token), labelToken, TokenKeySize)
}

// TokenTranscript returns T, the SHA-256 of the length-prefixed PKa, PKb,
// client id and Na. It uses the same length-prefix encoding as Commit.
func TokenTranscript(pka, pkb []byte, clientID string, na []byte) []byte {
	sum := sha256.Sum256(transcript(pka, pkb, []byte(clientID), na))
	return sum[:]
}

// TokenProof returns HMAC-SHA256(key, role || transcript). role is RoleClient
// or RoleServer.
func TokenProof(key []byte, role string, transcript []byte) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(role))
	mac.Write(transcript)
	return mac.Sum(nil)
}

// VerifyTokenProof reports whether proof matches TokenProof(key, role,
// transcript) in constant time.
func VerifyTokenProof(key []byte, role string, transcript, proof []byte) bool {
	return hmac.Equal(proof, TokenProof(key, role, transcript))
}
