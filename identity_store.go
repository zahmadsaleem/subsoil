package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"net/url"
	"time"

	"github.com/ory/fosite"
	bolt "go.etcd.io/bbolt"
)

const (
	oauthCodes    = "oauth_codes"
	oauthPKCE     = "oauth_pkce"
	oauthOpenID   = "oauth_openid"
	oauthAccess   = "oauth_access"
	oauthRefresh  = "oauth_refresh"
	identityUsers = "users"
	identityNames = "usernames"
	identityEmail = "email_addresses"
	identityLinks = "verification_links"
	identityLogin = "login_sessions"
	identityApps  = "clients"
	identityKeys  = "keys"
)

var identityBuckets = []string{
	oauthCodes, oauthPKCE, oauthOpenID, oauthAccess, oauthRefresh,
	identityUsers, identityNames, identityEmail, identityLinks, identityLogin, identityApps, identityKeys,
}

type identityStore struct {
	db *bolt.DB
}

type identityTransaction struct{}

func (s *identityStore) BeginTX(ctx context.Context) (context.Context, error) {
	tx, err := s.db.Begin(true)
	if err != nil {
		return ctx, err
	}
	return context.WithValue(ctx, identityTransaction{}, tx), nil
}

func (s *identityStore) Commit(ctx context.Context) error {
	return ctx.Value(identityTransaction{}).(*bolt.Tx).Commit()
}

func (s *identityStore) Rollback(ctx context.Context) error {
	return ctx.Value(identityTransaction{}).(*bolt.Tx).Rollback()
}

func (s *identityStore) read(ctx context.Context, run func(*bolt.Tx) error) error {
	if tx, ok := ctx.Value(identityTransaction{}).(*bolt.Tx); ok {
		return run(tx)
	}
	return s.db.View(run)
}

func (s *identityStore) write(ctx context.Context, run func(*bolt.Tx) error) error {
	if tx, ok := ctx.Value(identityTransaction{}).(*bolt.Tx); ok {
		return run(tx)
	}
	return s.db.Update(run)
}

func identityGet(bucket *bolt.Bucket, key []byte, result any) error {
	raw := bucket.Get(key)
	if raw == nil {
		return fosite.ErrNotFound
	}
	return json.Unmarshal(raw, result)
}

func identityPut(bucket *bolt.Bucket, key []byte, value any) error {
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return bucket.Put(key, raw)
}

func (s *identityStore) get(ctx context.Context, bucket, key string, result any) error {
	return s.read(ctx, func(tx *bolt.Tx) error {
		return identityGet(tx.Bucket([]byte(bucket)), []byte(key), result)
	})
}

func (s *identityStore) put(ctx context.Context, bucket, key string, value any) error {
	return s.write(ctx, func(tx *bolt.Tx) error {
		return identityPut(tx.Bucket([]byte(bucket)), []byte(key), value)
	})
}

type oauthRecord struct {
	ID                string
	RequestedAt       time.Time
	ClientID          string
	RequestedScopes   fosite.Arguments
	GrantedScopes     fosite.Arguments
	RequestedAudience fosite.Arguments
	GrantedAudience   fosite.Arguments
	Form              url.Values
	Session           *identitySession
	Expires           time.Time
	Inactive          bool
	AccessSignature   string
}

func oauthKey(value string) []byte {
	digest := sha256.Sum256([]byte(value))
	return digest[:]
}

func (s *identityStore) saveGrant(ctx context.Context, bucket, key, access string, req fosite.Requester, kind fosite.TokenType) error {
	session := req.GetSession().(*identitySession)
	record := oauthRecord{
		ID: req.GetID(), RequestedAt: req.GetRequestedAt(), ClientID: req.GetClient().GetID(),
		RequestedScopes: req.GetRequestedScopes(), GrantedScopes: req.GetGrantedScopes(),
		RequestedAudience: req.GetRequestedAudience(), GrantedAudience: req.GetGrantedAudience(),
		Form: req.GetRequestForm(), Session: session, Expires: session.GetExpiresAt(kind), AccessSignature: access,
	}
	return s.write(ctx, func(tx *bolt.Tx) error {
		return identityPut(tx.Bucket([]byte(bucket)), oauthKey(key), record)
	})
}

func (s *identityStore) loadGrant(ctx context.Context, bucket, key string, inactive error) (fosite.Requester, error) {
	var record oauthRecord
	err := s.read(ctx, func(tx *bolt.Tx) error {
		return identityGet(tx.Bucket([]byte(bucket)), oauthKey(key), &record)
	})
	if err != nil {
		return nil, err
	}
	client, err := s.GetClient(ctx, record.ClientID)
	if err != nil {
		return nil, err
	}
	req := &fosite.Request{
		ID: record.ID, RequestedAt: record.RequestedAt, Client: client,
		RequestedScope: record.RequestedScopes, GrantedScope: record.GrantedScopes,
		RequestedAudience: record.RequestedAudience, GrantedAudience: record.GrantedAudience,
		Form: record.Form, Session: record.Session,
	}
	if record.Inactive {
		return req, inactive
	}
	return req, nil
}

func (s *identityStore) deleteGrant(ctx context.Context, bucket, key string) error {
	return s.write(ctx, func(tx *bolt.Tx) error {
		return tx.Bucket([]byte(bucket)).Delete(oauthKey(key))
	})
}

func (s *identityStore) CreateAuthorizeCodeSession(ctx context.Context, key string, req fosite.Requester) error {
	return s.saveGrant(ctx, oauthCodes, key, "", req, fosite.AuthorizeCode)
}

func (s *identityStore) GetAuthorizeCodeSession(ctx context.Context, key string, _ fosite.Session) (fosite.Requester, error) {
	return s.loadGrant(ctx, oauthCodes, key, fosite.ErrInvalidatedAuthorizeCode)
}

func (s *identityStore) InvalidateAuthorizeCodeSession(ctx context.Context, key string) error {
	return s.write(ctx, func(tx *bolt.Tx) error {
		bucket := tx.Bucket([]byte(oauthCodes))
		key := oauthKey(key)
		var record oauthRecord
		if err := identityGet(bucket, key, &record); err != nil {
			return err
		}
		if record.Inactive {
			return fosite.ErrInvalidatedAuthorizeCode
		}
		record.Inactive = true
		return identityPut(bucket, key, record)
	})
}

func (s *identityStore) CreatePKCERequestSession(ctx context.Context, key string, req fosite.Requester) error {
	return s.saveGrant(ctx, oauthPKCE, key, "", req, fosite.AuthorizeCode)
}

func (s *identityStore) GetPKCERequestSession(ctx context.Context, key string, _ fosite.Session) (fosite.Requester, error) {
	return s.loadGrant(ctx, oauthPKCE, key, fosite.ErrNotFound)
}

func (s *identityStore) DeletePKCERequestSession(ctx context.Context, key string) error {
	return s.deleteGrant(ctx, oauthPKCE, key)
}

func (s *identityStore) CreateOpenIDConnectSession(ctx context.Context, key string, req fosite.Requester) error {
	return s.saveGrant(ctx, oauthOpenID, key, "", req, fosite.AuthorizeCode)
}

func (s *identityStore) GetOpenIDConnectSession(ctx context.Context, key string, _ fosite.Requester) (fosite.Requester, error) {
	return s.loadGrant(ctx, oauthOpenID, key, fosite.ErrNotFound)
}

func (s *identityStore) DeleteOpenIDConnectSession(ctx context.Context, key string) error {
	return s.deleteGrant(ctx, oauthOpenID, key)
}

func (s *identityStore) CreateAccessTokenSession(ctx context.Context, key string, req fosite.Requester) error {
	return s.saveGrant(ctx, oauthAccess, key, "", req, fosite.AccessToken)
}

func (s *identityStore) GetAccessTokenSession(ctx context.Context, key string, _ fosite.Session) (fosite.Requester, error) {
	return s.loadGrant(ctx, oauthAccess, key, fosite.ErrNotFound)
}

func (s *identityStore) DeleteAccessTokenSession(ctx context.Context, key string) error {
	return s.deleteGrant(ctx, oauthAccess, key)
}

func (s *identityStore) CreateRefreshTokenSession(ctx context.Context, key, access string, req fosite.Requester) error {
	return s.saveGrant(ctx, oauthRefresh, key, access, req, fosite.RefreshToken)
}

func (s *identityStore) GetRefreshTokenSession(ctx context.Context, key string, _ fosite.Session) (fosite.Requester, error) {
	return s.loadGrant(ctx, oauthRefresh, key, fosite.ErrInactiveToken)
}

func (s *identityStore) DeleteRefreshTokenSession(ctx context.Context, key string) error {
	return s.deleteGrant(ctx, oauthRefresh, key)
}

func (s *identityStore) RotateRefreshToken(ctx context.Context, id, signature string) error {
	return s.write(ctx, func(tx *bolt.Tx) error {
		refresh := tx.Bucket([]byte(oauthRefresh))
		key := oauthKey(signature)
		var record oauthRecord
		if err := identityGet(refresh, key, &record); err != nil {
			return err
		}
		if record.Inactive || record.ID != id {
			return fosite.ErrSerializationFailure
		}
		record.Inactive = true
		if err := identityPut(refresh, key, record); err != nil {
			return err
		}
		return tx.Bucket([]byte(oauthAccess)).Delete(oauthKey(record.AccessSignature))
	})
}

func (s *identityStore) RevokeRefreshToken(ctx context.Context, id string) error {
	return s.revokeGrant(ctx, oauthRefresh, id)
}

func (s *identityStore) RevokeAccessToken(ctx context.Context, id string) error {
	return s.revokeGrant(ctx, oauthAccess, id)
}

func (s *identityStore) revokeGrant(ctx context.Context, kind, id string) error {
	return s.write(ctx, func(tx *bolt.Tx) error {
		bucket := tx.Bucket([]byte(kind))
		cursor := bucket.Cursor()
		for key, raw := cursor.First(); key != nil; key, raw = cursor.Next() {
			var record oauthRecord
			if err := json.Unmarshal(raw, &record); err != nil {
				return err
			}
			if record.ID == id && !record.Inactive {
				record.Inactive = true
				if err := identityPut(bucket, key, record); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

func (s *identityStore) pruneGrants(now time.Time) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		for _, kind := range []string{oauthCodes, oauthPKCE, oauthOpenID, oauthAccess, oauthRefresh} {
			bucket := tx.Bucket([]byte(kind))
			cursor := bucket.Cursor()
			for key, raw := cursor.First(); key != nil; key, raw = cursor.Next() {
				var record oauthRecord
				if err := json.Unmarshal(raw, &record); err != nil {
					return err
				}
				if !record.Expires.IsZero() && !record.Expires.After(now) {
					if err := cursor.Delete(); err != nil {
						return err
					}
				}
			}
		}
		return nil
	})
}
