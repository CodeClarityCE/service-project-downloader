package main

import (
	"errors"
	"fmt"

	"github.com/CodeClarityCE/utility-boilerplates"
	codeclarity "github.com/CodeClarityCE/utility-types/codeclarity_db"
)

// ErrTokenUnreadable is returned when the integration's stored token cannot be decrypted.
var ErrTokenUnreadable = errors.New("TokenUnreadable")

// accessToken decrypts the integration's token, sealed by the API for this row and field.
// An integration without a token clones anonymously.
func accessToken(integration codeclarity.Integration) (string, error) {
	sealed := integration.AccessTokenEncrypted
	if sealed == (codeclarity.EncryptedSecret{}) {
		return "", nil
	}
	cipher, err := boilerplates.LoadSecretsCipher()
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrTokenUnreadable, err)
	}
	token, err := cipher.Decrypt(boilerplates.EncryptedSecret(sealed), "integration.access_token:"+integration.Id.String())
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrTokenUnreadable, err)
	}
	return token, nil
}
