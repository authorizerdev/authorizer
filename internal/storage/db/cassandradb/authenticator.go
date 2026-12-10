package cassandradb

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/gocql/gocql"
	"github.com/google/uuid"

	"github.com/authorizerdev/authorizer/internal/storage/schemas"
)

func (p *provider) AddAuthenticator(ctx context.Context, authenticators *schemas.Authenticator) (*schemas.Authenticator, error) {
	exists, _ := p.GetAuthenticatorDetailsByUserId(ctx, authenticators.UserID, authenticators.Method)
	if exists != nil {
		return authenticators, nil
	}

	if authenticators.ID == "" {
		authenticators.ID = uuid.New().String()
	}

	authenticators.CreatedAt = time.Now().Unix()
	authenticators.UpdatedAt = time.Now().Unix()

	// Column names are sourced from the `cql` struct tag (not json.Marshal, which
	// drops json:"-" fields — see buildCQLColumnMap). Secret (raw TOTP seed) and
	// RecoveryCodes are exactly the sensitive fields a maintainer might later tag
	// json:"-" for API safety; the cql tag keeps them persisted regardless.
	authenticatorsMap := buildCQLColumnMap(authenticators)

	fields := "("
	placeholders := "("
	var insertValues []interface{}
	for key, value := range authenticatorsMap {
		if value != nil {
			fields += key + ","
			placeholders += "?,"
			insertValues = append(insertValues, value)
		}
	}

	fields = fields[:len(fields)-1] + ")"
	placeholders = placeholders[:len(placeholders)-1] + ")"

	// IF NOT EXISTS only guards the partition key (id) — a freshly generated UUID that
	// never collides — so it is NOT a uniqueness guard on user_id+method. That is
	// enforced by the GetAuthenticatorDetailsByUserId check-then-insert above, which
	// carries the same inherent TOCTOU race as any non-partition-key guard in Cassandra.
	query := fmt.Sprintf("INSERT INTO %s %s VALUES %s IF NOT EXISTS", KeySpace+"."+schemas.Collections.Authenticators, fields, placeholders)
	err := p.db.Query(query, insertValues...).Exec()
	if err != nil {
		return nil, err
	}

	return authenticators, nil
}

func (p *provider) UpdateAuthenticator(ctx context.Context, authenticators *schemas.Authenticator) (*schemas.Authenticator, error) {
	authenticators.UpdatedAt = time.Now().Unix()

	// Column names are sourced from the `cql` struct tag (not json.Marshal, which
	// drops json:"-" fields such as a future secret — see buildCQLColumnMap).
	authenticatorsMap := buildCQLColumnMap(authenticators)

	updateFields := ""
	var updateValues []interface{}
	for key, value := range authenticatorsMap {
		if key == "id" {
			continue
		}

		if key == "_key" {
			continue
		}

		if value == nil {
			updateFields += fmt.Sprintf("%s = null, ", key)
			continue
		}

		updateFields += fmt.Sprintf("%s = ?, ", key)
		updateValues = append(updateValues, value)
	}
	updateFields = strings.Trim(updateFields, " ")
	updateFields = strings.TrimSuffix(updateFields, ",")

	updateValues = append(updateValues, authenticators.ID)
	query := fmt.Sprintf("UPDATE %s SET %s WHERE id = ?", KeySpace+"."+schemas.Collections.Authenticators, updateFields)
	// Server-stamped: AddAuthenticator and the two conditional updates on this
	// partition are lightweight transactions, whose timestamps come from the
	// Paxos ballot. A client-stamped write here would sit in a different clock
	// domain and could be dropped silently. See AddSessionToken.
	err := p.db.Query(query, updateValues...).DefaultTimestamp(false).Exec()
	if err != nil {
		return nil, err
	}

	return authenticators, nil
}

// UpdateAuthenticatorSecretAndVerifiedAt writes only secret and verified_at,
// leaving recovery_codes to ConsumeAuthenticatorRecoveryCode.
//
// IF EXISTS is load-bearing, not decoration: a plain CQL UPDATE is an upsert, so
// without it an admin MFA reset that deletes the row mid-flight would be
// followed by this write RESURRECTING it — a ghost authenticator with a secret
// and no recovery codes, which would then be treated as an enrolled factor.
func (p *provider) UpdateAuthenticatorSecretAndVerifiedAt(ctx context.Context, id, secret string, verifiedAt int64) error {
	query := fmt.Sprintf("UPDATE %s SET secret = ?, verified_at = ?, updated_at = ? WHERE id = ? IF EXISTS", KeySpace+"."+schemas.Collections.Authenticators)
	// The applied bool is deliberately discarded: "the row was already gone" is
	// the documented no-op, not a failure.
	_, err := p.db.Query(query, secret, verifiedAt, time.Now().Unix(), id).MapScanCAS(map[string]interface{}{})
	return err
}

// ConsumeAuthenticatorRecoveryCode swaps the recovery-code blob only while the
// row still holds oldCodes. `id` is the partition key, so the IF clause makes
// this a lightweight transaction — Cassandra serialises it through Paxos on
// that partition and reports whether it applied, which is the one construct in
// CQL that can decide this race. MapScanCAS is used rather than ScanCAS because
// a rejected LWT returns the compared columns and the map absorbs them without
// the destination arguments having to match.
func (p *provider) ConsumeAuthenticatorRecoveryCode(ctx context.Context, id, oldCodes, newCodes string) (bool, error) {
	query := fmt.Sprintf("UPDATE %s SET recovery_codes = ?, updated_at = ? WHERE id = ? IF recovery_codes = ?", KeySpace+"."+schemas.Collections.Authenticators)
	applied, err := p.db.Query(query, newCodes, time.Now().Unix(), id, oldCodes).MapScanCAS(map[string]interface{}{})
	if err != nil {
		return false, err
	}
	return applied, nil
}

func (p *provider) GetAuthenticatorDetailsByUserId(ctx context.Context, userId string, authenticatorType string) (*schemas.Authenticator, error) {
	var authenticators schemas.Authenticator
	query := fmt.Sprintf("SELECT id, user_id, method, secret, recovery_codes, verified_at, created_at, updated_at FROM %s WHERE user_id = ? AND method = ? LIMIT 1 ALLOW FILTERING", KeySpace+"."+schemas.Collections.Authenticators)
	err := firstRow(p.db.Query(query, userId, authenticatorType).Consistency(gocql.One))(&authenticators.ID, &authenticators.UserID, &authenticators.Method, &authenticators.Secret, &authenticators.RecoveryCodes, &authenticators.VerifiedAt, &authenticators.CreatedAt, &authenticators.UpdatedAt)
	if err != nil {
		return nil, err
	}
	return &authenticators, nil
}

// DeleteAuthenticatorsByUserID removes every authenticator row for a user.
// user_id is not the partition key (id is), so DELETE cannot filter on it
// directly — mirrors DeleteUser's session cleanup: look up matching ids via
// ALLOW FILTERING, then delete each by its partition key. Used by admin MFA
// reset.
func (p *provider) DeleteAuthenticatorsByUserID(ctx context.Context, userID string) error {
	getIDsQuery := fmt.Sprintf("SELECT id FROM %s WHERE user_id = ? ALLOW FILTERING", KeySpace+"."+schemas.Collections.Authenticators)
	scanner := p.db.Query(getIDsQuery, userID).Iter().Scanner()
	var ids []string
	for scanner.Next() {
		var id string
		if err := scanner.Scan(&id); err != nil {
			return err
		}
		ids = append(ids, id)
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	for _, id := range ids {
		deleteQuery := fmt.Sprintf("DELETE FROM %s WHERE id = ?", KeySpace+"."+schemas.Collections.Authenticators)
		// Server-stamped; see UpdateAuthenticator above.
		if err := p.db.Query(deleteQuery, id).DefaultTimestamp(false).Exec(); err != nil {
			return err
		}
	}
	return nil
}
