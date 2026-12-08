package credentials

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"fmt"
	"math/big"
	"time"

	"github.com/godbus/dbus/v5"
)

const (
	secretServiceInterface = "org.freedesktop.Secret.Service"
	encryptedSession       = "dh-ietf1024-sha256-aes128-cbc-pkcs7"
	recordContentType      = "application/octet-stream"
	oakleyGroupSize        = 128
	// RFC 2409, Second Oakley Group, as required by the Secret Service API.
	oakleyGroupPrime = "FFFFFFFFFFFFFFFFC90FDAA22168C234C4C6628B80DC1CD129024E088A67CC74" +
		"020BBEA63B139B22514A08798E3404DDEF9519B3CD3A431B302B0A6DF25F1437" +
		"4FE1356D6D51C245E485B576625E7EC6F44C42E9A637ED6B0BFF5CB6F406B7ED" +
		"EE386BFB5A899FA5AE9F24117C4B1FE649286651ECE65381FFFFFFFFFFFFFFFF"
)

var ErrSessionEncryption = errors.New("secret service could not establish the required encrypted session")

type secretSession struct {
	bus   *localBus
	path  dbus.ObjectPath
	block cipher.Block
}

type busSecret struct {
	Session     dbus.ObjectPath
	Parameters  []byte
	Value       []byte
	ContentType string
}

func (bus *localBus) openSecretSession(ctx context.Context) (*secretSession, error) {
	prime, ok := new(big.Int).SetString(oakleyGroupPrime, 16)
	if !ok {
		return nil, ErrSessionEncryption
	}
	two := big.NewInt(2)
	order := new(big.Int).Rsh(new(big.Int).Sub(prime, big.NewInt(1)), 1)
	limit := new(big.Int).Sub(order, two)
	private, err := rand.Int(rand.Reader, limit)
	if err != nil {
		return nil, ErrSessionEncryption
	}
	private.Add(private, two)
	privateLimbs := private.Bits()
	defer clear(privateLimbs[:cap(privateLimbs)])

	public := new(big.Int).Exp(two, private, prime).FillBytes(make([]byte, oakleyGroupSize))
	var reply dbus.Variant
	var path dbus.ObjectPath
	err = bus.conn.Object(bus.owner, servicePath).CallWithContext(ctx,
		secretServiceInterface+".OpenSession", 0, encryptedSession, dbus.MakeVariant(public)).Store(&reply, &path)
	if err != nil || !path.IsValid() || path == "/" {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errors.Join(ErrSessionEncryption, bus.verifyOwner(ctx))
	}
	session := &secretSession{bus: bus, path: path}
	peer, ok := reply.Value().([]byte)
	if !ok || len(peer) == 0 || len(peer) > oakleyGroupSize {
		return nil, errors.Join(ErrSessionEncryption, session.close())
	}
	peerNumber := new(big.Int).SetBytes(peer)
	upper := new(big.Int).Sub(prime, two)
	if peerNumber.Cmp(two) < 0 || peerNumber.Cmp(upper) > 0 ||
		new(big.Int).Exp(peerNumber, order, prime).Cmp(big.NewInt(1)) != 0 {
		return nil, errors.Join(ErrSessionEncryption, session.close())
	}
	sharedNumber := new(big.Int).Exp(peerNumber, private, prime)
	shared := sharedNumber.FillBytes(make([]byte, oakleyGroupSize))
	defer clear(shared)
	sharedLimbs := sharedNumber.Bits()
	clear(sharedLimbs[:cap(sharedLimbs)])
	key, err := hkdf.Key(sha256.New, shared, nil, "", aes.BlockSize)
	if err != nil {
		return nil, errors.Join(ErrSessionEncryption, session.close())
	}
	defer clear(key)
	session.block, err = aes.NewCipher(key)
	if err != nil {
		return nil, errors.Join(ErrSessionEncryption, session.close())
	}
	return session, nil
}

func (session *secretSession) close() error {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	err := session.bus.conn.Object(session.bus.owner, session.path).
		CallWithContext(ctx, "org.freedesktop.Secret.Session.Close", 0).Err
	if err != nil {
		return fmt.Errorf("close the encrypted session: %w", serviceConnectionFailure(err))
	}
	return nil
}

func (session *secretSession) seal(payload []byte) (busSecret, error) {
	padding := aes.BlockSize - len(payload)%aes.BlockSize
	ciphertext := make([]byte, len(payload)+padding)
	copy(ciphertext, payload)
	for index := len(payload); index < len(ciphertext); index++ {
		ciphertext[index] = byte(padding)
	}
	iv := make([]byte, aes.BlockSize)
	if _, err := rand.Read(iv); err != nil {
		clear(ciphertext)
		return busSecret{}, ErrSessionEncryption
	}
	cipher.NewCBCEncrypter(session.block, iv).CryptBlocks(ciphertext, ciphertext)
	return busSecret{Session: session.path, Parameters: iv, Value: ciphertext, ContentType: recordContentType}, nil
}

func (session *secretSession) open(secret busSecret) ([]byte, error) {
	size := len(secret.Value)
	// The provider may normalize the MIME type. The authenticated local bus,
	// session and versioned credential record provide the binding.
	if secret.Session != session.path || len(secret.Parameters) != aes.BlockSize ||
		size == 0 || size > maxRecordBytes+aes.BlockSize || size%aes.BlockSize != 0 {
		return nil, ErrInvalidRecord
	}
	plaintext := make([]byte, size)
	cipher.NewCBCDecrypter(session.block, secret.Parameters).CryptBlocks(plaintext, secret.Value)
	padding := int(plaintext[size-1])
	valid := subtle.ConstantTimeLessOrEq(1, padding) & subtle.ConstantTimeLessOrEq(padding, aes.BlockSize)
	for index := 1; index <= aes.BlockSize; index++ {
		inPadding := subtle.ConstantTimeLessOrEq(index, padding)
		matches := subtle.ConstantTimeByteEq(plaintext[size-index], byte(padding))
		valid &= subtle.ConstantTimeSelect(inPadding, matches, 1)
	}
	if valid != 1 || size-padding > maxRecordBytes {
		clear(plaintext)
		return nil, ErrInvalidRecord
	}
	return plaintext[:size-padding], nil
}
