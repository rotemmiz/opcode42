package push

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
)

const notificationContext = "OpenCode mobile notifications v2"

func agreeV2(deviceID, phoneKey string) (string, []byte, error) {
	raw, err := base64.StdEncoding.DecodeString(phoneKey)
	if err != nil || base64.StdEncoding.EncodeToString(raw) != phoneKey {
		return "", nil, invalidV2Key
	}
	curve := ecdh.P256()
	phone, err := curve.NewPublicKey(raw)
	if err != nil {
		return "", nil, invalidV2Key
	}
	server, err := curve.GenerateKey(rand.Reader)
	if err != nil {
		return "", nil, err
	}
	shared, err := server.ECDH(phone)
	if err != nil {
		return "", nil, err
	}
	secret, err := hkdf.Key(sha256.New, shared, []byte(deviceID), notificationContext, 32)
	return base64.StdEncoding.EncodeToString(server.PublicKey().Bytes()), secret, err
}

func sealV2(device v2Phone, plaintext []byte) (string, error) {
	block, err := aes.NewCipher(device.Secret)
	if err != nil {
		return "", err
	}
	aead, err := cipher.NewGCMWithRandomNonce(block)
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(aead.Seal(nil, nil, plaintext,
		[]byte(notificationContext+":"+device.ID))), nil
}
