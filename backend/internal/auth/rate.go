package auth

import (
	"context"
	"errors"
	"math"
	"net/netip"
	"time"
)

type attemptBucket struct {
	scope   int16
	key     string
	limit   int
	started time.Time
}

func (s *Service) reserveAttempts(ctx context.Context, login string, ip netip.Addr) ([]attemptBucket, error) {
	if !ip.IsValid() || ip.Zone() != "" {
		return nil, errors.New("invalid password request source")
	}

	buckets := []attemptBucket{
		{scope: 1, key: ip.Unmap().String(), limit: s.limits.LoginAttemptsPerIP},
		{scope: 2, key: login, limit: s.limits.LoginAttemptsPerLogin},
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer rollback(tx)

	for i := range buckets {
		bucket := &buckets[i]
		var attempts int
		var retrySeconds float64
		err := tx.QueryRow(ctx, `INSERT INTO login_attempts AS b (scope,key,started_at,expires_at,attempts)
			VALUES ($1,$2,statement_timestamp(),statement_timestamp() + make_interval(secs => $3::int),1)
			ON CONFLICT (scope,key) DO UPDATE SET
				started_at = CASE WHEN b.expires_at <= EXCLUDED.started_at THEN EXCLUDED.started_at ELSE b.started_at END,
				attempts = CASE WHEN b.expires_at <= EXCLUDED.started_at THEN 1 ELSE b.attempts + 1 END,
				expires_at = CASE WHEN b.expires_at <= EXCLUDED.started_at THEN EXCLUDED.expires_at ELSE b.expires_at END
			RETURNING attempts, started_at, extract(epoch FROM expires_at - clock_timestamp())::float8`,
			bucket.scope, bucket.key, int(s.limits.LoginWindow/time.Second),
		).Scan(&attempts, &bucket.started, &retrySeconds)
		if err != nil {
			return nil, err
		}
		if attempts > bucket.limit {
			return nil, RateLimited{RetryAfter: max(1, int(math.Ceil(retrySeconds)))}
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return buckets, nil
}

func (s *Service) releaseSuccessfulAttempt(ctx context.Context, buckets []attemptBucket) error {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer rollback(tx)

	for _, bucket := range buckets {
		if _, err := tx.Exec(ctx, `UPDATE login_attempts SET attempts = attempts - 1
			WHERE scope = $1 AND key = $2 AND started_at = $3 AND attempts > 0`,
			bucket.scope, bucket.key, bucket.started); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

func (s *Service) Cleanup(ctx context.Context) error {
	_, err := s.db.Exec(ctx, `DELETE FROM login_attempts WHERE (scope,key) IN (
		SELECT scope,key FROM login_attempts WHERE expires_at <= statement_timestamp()
		ORDER BY expires_at LIMIT 10000 FOR UPDATE SKIP LOCKED)`)
	if err != nil {
		return err
	}

	_, err = s.db.Exec(ctx, `DELETE FROM sessions WHERE id IN (
		SELECT id FROM sessions WHERE idle_expires_at <= statement_timestamp()
		ORDER BY idle_expires_at LIMIT 10000 FOR UPDATE SKIP LOCKED)`)
	return err
}
