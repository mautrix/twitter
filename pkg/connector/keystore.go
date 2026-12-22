package connector

import (
	"context"
	"fmt"
	"maps"
	"sync"

	"github.com/rs/zerolog"
	"maunium.net/go/mautrix/bridgev2"

	"go.mau.fi/mautrix-twitter/pkg/twittermeow/crypto"
	"go.mau.fi/mautrix-twitter/pkg/twittermeow/methods"
)

// userLoginKeyStore stores cryptographic keys.
// User-level keys (signing key) are stored in UserLoginMetadata.
// Conversation-level keys (conversation keys, tokens) are stored in PortalMetadata.
// All methods are thread-safe.
type userLoginKeyStore struct {
	login     *bridgev2.UserLogin
	connector *TwitterConnector
	meta      *UserLoginMetadata
	mu        sync.RWMutex
}

func newUserLoginKeyStore(login *bridgev2.UserLogin, connector *TwitterConnector) *userLoginKeyStore {
	return &userLoginKeyStore{
		login:     login,
		connector: connector,
		meta:      login.Metadata.(*UserLoginMetadata),
	}
}

// getPortalMetadata looks up a portal by conversation ID and returns its metadata.
func (ks *userLoginKeyStore) getPortalMetadata(ctx context.Context, conversationID string) (*PortalMetadata, *bridgev2.Portal, error) {
	portalKey := MakePortalKeyForConversation(conversationID, ks.login.ID, ks.connector.br.Config.SplitPortals)
	portal, err := ks.connector.br.GetPortalByKey(ctx, portalKey)
	if err != nil {
		return nil, nil, err
	}
	return portal.Metadata.(*PortalMetadata), portal, nil
}

const conversationKeyNotForUsVersion = "v2:"

func (ks *userLoginKeyStore) conversationKeyNotForUsMarker() string {
	return conversationKeyNotForUsVersion + ks.meta.SigningKeyVersion
}

func (ks *userLoginKeyStore) GetConversationKey(ctx context.Context, conversationID, keyVersion string) (*crypto.ConversationKey, error) {
	log := zerolog.Ctx(ctx)
	ks.mu.RLock()
	defer ks.mu.RUnlock()

	meta, _, err := ks.getPortalMetadata(ctx, conversationID)
	if err != nil {
		log.Warn().Err(err).
			Str("conversation_id", conversationID).
			Str("key_version", keyVersion).
			Msg("Failed to get portal metadata for conversation key")
		return nil, err
	}

	if _, ok := meta.ConversationKeys[keyVersion]; !ok {
		if marker, ok := meta.ConversationKeysNotForUs[keyVersion]; ok && marker == ks.conversationKeyNotForUsMarker() {
			return nil, crypto.ErrKeyNotForUs
		}
	}

	if meta.ConversationKeys == nil {
		log.Info().
			Str("conversation_id", conversationID).
			Str("key_version", keyVersion).
			Msg("No conversation keys in portal metadata")
		return nil, crypto.ErrKeyNotFound
	}

	data, ok := meta.ConversationKeys[keyVersion]
	if !ok {
		log.Info().
			Str("conversation_id", conversationID).
			Str("key_version", keyVersion).
			Int("total_keys", len(meta.ConversationKeys)).
			Msg("Conversation key not found in portal metadata")
		return nil, crypto.ErrKeyNotFound
	}

	log.Trace().
		Str("conversation_id", conversationID).
		Str("key_version", keyVersion).
		Int("key_length", len(data.Key)).
		Time("created_at", data.CreatedAt).
		Msg("Retrieved conversation key from portal metadata")

	return &crypto.ConversationKey{
		ConversationID: conversationID,
		KeyVersion:     data.KeyVersion,
		Key:            data.Key,
		CreatedAt:      data.CreatedAt,
		ExpiresAt:      data.ExpiresAt,
	}, nil
}

func (ks *userLoginKeyStore) PutConversationKey(ctx context.Context, key *crypto.ConversationKey) error {
	log := zerolog.Ctx(ctx)
	if key == nil {
		return fmt.Errorf("conversation key cannot be nil")
	}

	ks.mu.Lock()

	meta, portal, err := ks.getPortalMetadata(ctx, key.ConversationID)
	if err != nil {
		log.Err(err).
			Str("conversation_id", key.ConversationID).
			Str("key_version", key.KeyVersion).
			Msg("Failed to get portal metadata for storing conversation key")
		ks.mu.Unlock()
		return err
	}

	firstKey := len(meta.ConversationKeys) == 0
	conversationKeys := maps.Clone(meta.ConversationKeys)
	if conversationKeys == nil {
		conversationKeys = make(map[string]*ConversationKeyData)
	}

	log.Info().
		Str("conversation_id", key.ConversationID).
		Str("key_version", key.KeyVersion).
		Int("key_length", len(key.Key)).
		Int("total_keys_before", len(meta.ConversationKeys)).
		Msg("Storing conversation key in portal metadata")

	conversationKeys[key.KeyVersion] = &ConversationKeyData{
		KeyVersion: key.KeyVersion,
		Key:        key.Key,
		CreatedAt:  key.CreatedAt,
		ExpiresAt:  key.ExpiresAt,
	}
	meta.ConversationKeys = conversationKeys
	if _, hadNotForUs := meta.ConversationKeysNotForUs[key.KeyVersion]; hadNotForUs {
		notForUs := maps.Clone(meta.ConversationKeysNotForUs)
		delete(notForUs, key.KeyVersion)
		meta.ConversationKeysNotForUs = notForUs
	}

	err = portal.Save(ctx)
	if err != nil {
		log.Err(err).
			Str("conversation_id", key.ConversationID).
			Str("key_version", key.KeyVersion).
			Msg("Failed to save portal metadata with conversation key")
	} else {
		log.Info().
			Str("conversation_id", key.ConversationID).
			Str("key_version", key.KeyVersion).
			Int("total_keys_after", len(meta.ConversationKeys)).
			Msg("Successfully saved conversation key to portal metadata")
	}
	ks.mu.Unlock()
	if err == nil && firstKey {
		portal.UpdateCapabilities(ctx, ks.login, true)
	}
	return err
}

func (ks *userLoginKeyStore) PutConversationKeyNotForUs(ctx context.Context, conversationID, keyVersion string) error {
	ks.mu.Lock()
	defer ks.mu.Unlock()

	meta, portal, err := ks.getPortalMetadata(ctx, conversationID)
	if err != nil {
		return err
	}
	marker := ks.conversationKeyNotForUsMarker()
	if existing, ok := meta.ConversationKeysNotForUs[keyVersion]; ok && existing == marker {
		return nil
	}
	notForUs := maps.Clone(meta.ConversationKeysNotForUs)
	if notForUs == nil {
		notForUs = make(map[string]string)
	}
	notForUs[keyVersion] = marker
	meta.ConversationKeysNotForUs = notForUs
	return portal.Save(ctx)
}

func (ks *userLoginKeyStore) DeleteConversationKey(ctx context.Context, conversationID, keyVersion string) error {
	ks.mu.Lock()
	defer ks.mu.Unlock()

	meta, portal, err := ks.getPortalMetadata(ctx, conversationID)
	if err != nil {
		return err
	}

	if meta.ConversationKeys != nil {
		conversationKeys := maps.Clone(meta.ConversationKeys)
		delete(conversationKeys, keyVersion)
		meta.ConversationKeys = conversationKeys
	}
	return portal.Save(ctx)
}

func (ks *userLoginKeyStore) GetLatestConversationKey(ctx context.Context, conversationID string) (*crypto.ConversationKey, error) {
	log := zerolog.Ctx(ctx)
	ks.mu.RLock()
	defer ks.mu.RUnlock()

	meta, _, err := ks.getPortalMetadata(ctx, conversationID)
	if err != nil {
		log.Warn().Err(err).
			Str("conversation_id", conversationID).
			Msg("Failed to get portal metadata for latest conversation key")
		return nil, err
	}

	if len(meta.ConversationKeys) == 0 {
		log.Info().
			Str("conversation_id", conversationID).
			Msg("No conversation keys found in portal metadata")
		return nil, crypto.ErrKeyNotFound
	}

	var latest *ConversationKeyData
	for _, data := range meta.ConversationKeys {
		if latest == nil || methods.CompareSnowflake(data.KeyVersion, latest.KeyVersion) > 0 {
			latest = data
		}
	}

	log.Trace().
		Str("conversation_id", conversationID).
		Str("latest_key_version", latest.KeyVersion).
		Int("total_keys", len(meta.ConversationKeys)).
		Int("key_length", len(latest.Key)).
		Time("created_at", latest.CreatedAt).
		Msg("Retrieved latest conversation key from portal metadata")

	return &crypto.ConversationKey{
		ConversationID: conversationID,
		KeyVersion:     latest.KeyVersion,
		Key:            latest.Key,
		CreatedAt:      latest.CreatedAt,
		ExpiresAt:      latest.ExpiresAt,
	}, nil
}

func (ks *userLoginKeyStore) GetOwnSigningKey(ctx context.Context) (*crypto.SigningKeyPair, error) {
	log := zerolog.Ctx(ctx)

	ks.mu.RLock()
	secretKey := ks.meta.SecretKey
	signingKey := ks.meta.SigningKey
	signingKeyVersion := ks.meta.SigningKeyVersion
	loginID := ParseUserLoginID(ks.login.ID)
	ks.mu.RUnlock()

	log.Info().
		Bool("has_secret_key", secretKey != "").
		Bool("has_signing_key", signingKey != "").
		Str("signing_key_version", signingKeyVersion).
		Str("login_id", loginID).
		Msg("GetOwnSigningKey called")

	if secretKey == "" && signingKey == "" {
		log.Warn().Msg("No signing keys found in metadata")
		return nil, crypto.ErrKeyNotFound
	}
	key, err := crypto.LoadSigningKeyPair(loginID, signingKeyVersion, signingKey, secretKey)
	if err != nil {
		log.Err(err).Msg("Failed to load signing key pair")
		return nil, err
	}
	log.Info().
		Bool("has_signing_key_obj", key.SigningKey != nil).
		Bool("has_decrypt_key_obj", key.DecryptKey != nil).
		Msg("Successfully loaded signing key pair")
	return key, nil
}

func (ks *userLoginKeyStore) PutOwnSigningKey(ctx context.Context, key *crypto.SigningKeyPair) error {
	if key == nil {
		return fmt.Errorf("signing key cannot be nil")
	}

	tc, ok := ks.login.Client.(*TwitterClient)
	if !ok {
		return bridgev2.ErrNotLoggedIn
	}

	ks.mu.Lock()
	defer ks.mu.Unlock()

	return tc.saveUserLogin(ctx, func(meta *UserLoginMetadata) {
		meta.SecretKey = key.DecryptKeyB64
		meta.SigningKey = key.SigningKeyB64
		meta.SigningKeyVersion = key.KeyVersion
	})
}

func (ks *userLoginKeyStore) GetPublicKey(_ context.Context, _, _ string) (*crypto.PublicKeyInfo, error) {
	return nil, crypto.ErrKeyNotFound
}

func (ks *userLoginKeyStore) PutPublicKey(_ context.Context, _ *crypto.PublicKeyInfo) error {
	return nil
}

func (ks *userLoginKeyStore) GetConversationToken(ctx context.Context, conversationID string) (string, error) {
	ks.mu.RLock()
	defer ks.mu.RUnlock()

	meta, _, err := ks.getPortalMetadata(ctx, conversationID)
	if err != nil {
		return "", err
	}

	if meta.ConversationToken == "" {
		return "", crypto.ErrKeyNotFound
	}
	return meta.ConversationToken, nil
}

func (ks *userLoginKeyStore) PutConversationToken(ctx context.Context, conversationID, token string) error {
	log := zerolog.Ctx(ctx)
	ks.mu.Lock()
	defer ks.mu.Unlock()

	meta, portal, err := ks.getPortalMetadata(ctx, conversationID)
	if err != nil {
		log.Err(err).
			Str("conversation_id", conversationID).
			Msg("Failed to get portal metadata for storing conversation token")
		return err
	}

	meta.ConversationToken = token
	return portal.Save(ctx)
}
