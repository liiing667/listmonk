package core

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"strings"

	"github.com/knadh/listmonk/models"
	"github.com/labstack/echo/v5"
	"github.com/lib/pq"
)

var bounceQuerySortFields = []string{"email", "campaign_name", "source", models.FieldCreatedAt, "type"}

// QueryBounces retrieves paginated bounce entries based on the given params.
// It also returns the total number of bounce records within the permitted lists.
func (c *Core) QueryBounces(campID, subID int, source, typ, orderBy, order string, offset, limit int, allLists bool, listIDs []int) ([]models.Bounce, int, error) {
	if !strSliceContains(orderBy, bounceQuerySortFields) {
		orderBy = models.FieldCreatedAt
	}
	if order != models.OrderAsc && order != models.OrderDesc {
		order = models.OrderDesc
	}

	if orderBy == "campaign_name" {
		orderBy = "campaigns.name"
	}

	out := []models.Bounce{}
	stmt := strings.ReplaceAll(c.q.QueryBounces, "%order%", orderBy+" "+order+", bounces.id "+order)
	if err := c.db.Select(&out, stmt, 0, campID, subID, source, typ, offset, limit, allLists, pq.Array(listIDs)); err != nil {
		c.log.Printf("error fetching bounces: %v", err)
		return nil, 0, echo.NewHTTPError(http.StatusInternalServerError,
			c.i18n.Ts("globals.messages.errorFetching", "name", "{globals.terms.bounce}", "error", pqErrMsg(err)))
	}

	total := 0
	if len(out) > 0 {
		total = out[0].Total
	}

	return out, total, nil
}

// GetBounce retrieves bounce entries based on the given params.
func (c *Core) GetBounce(id int, allLists bool, listIDs []int) (models.Bounce, error) {
	var out []models.Bounce
	stmt := strings.ReplaceAll(c.q.QueryBounces, "%order%", "id "+models.OrderAsc)
	if err := c.db.Select(&out, stmt, id, 0, 0, "", "", 0, 1, allLists, pq.Array(listIDs)); err != nil {
		c.log.Printf("error fetching bounces: %v", err)
		return models.Bounce{}, echo.NewHTTPError(http.StatusInternalServerError,
			c.i18n.Ts("globals.messages.errorFetching", "name", "{globals.terms.bounce}", "error", pqErrMsg(err)))
	}

	if len(out) == 0 {
		return models.Bounce{}, echo.NewHTTPError(http.StatusBadRequest,
			c.i18n.Ts("globals.messages.notFound", "name", "{globals.terms.bounce}"))

	}

	return out[0], nil
}

// RecordBounce records a new bounce.
func (c *Core) RecordBounce(b models.Bounce) error {
	action, ok := c.consts.BounceActions[b.Type]
	if !ok {
		return echo.NewHTTPError(http.StatusBadRequest, c.i18n.Ts("globals.messages.invalidData")+": "+b.Type)
	}

	// Derive a stable report/recipient-scoped key. The key makes retries and
	// duplicate deliveries from multiple receiver instances idempotent without
	// collapsing distinct reports for the same person and bounce type.
	b.EventKey = b.EventIdentityKey()

	var (
		subscriberID int
		recordedType string
	)
	err := c.q.RecordBounce.QueryRowxContext(context.Background(), b.SubscriberUUID,
		b.Email,
		b.CampaignUUID,
		b.Type,
		b.Source,
		b.Meta,
		b.CreatedAt,
		b.EventKey,
		b.ReportID,
		b.ReportIdentity,
		b.RecipientKey,
	).Scan(&subscriberID, &recordedType)

	if err != nil {
		// A bounce without a resolvable subscriber follows the legacy contract
		// and is not a processing failure.
		if errors.Is(err, sql.ErrNoRows) {
			c.log.Printf("bounced subscriber (%s / %s) not found", b.SubscriberUUID, b.Email)
			return nil
		}

		if pqErr, ok := err.(*pq.Error); ok && pqErr.Column == "subscriber_id" {
			c.log.Printf("bounced subscriber (%s / %s) not found", b.SubscriberUUID, b.Email)
			return nil
		}

		c.log.Printf("error recording bounce: %v", err)
		return err
	}

	// Apply the threshold action in a row-locked transaction. Counting after
	// the event is committed and locking the subscriber serializes the check
	// across concurrent processes/instances. The old CTE computed its count
	// from one statement snapshot and could miss a threshold when two events
	// for the same subscriber were committed concurrently.
	tx, err := c.db.Beginx()
	if err != nil {
		c.log.Printf("error beginning bounce threshold transaction: %v", err)
		return err
	}
	defer tx.Rollback()

	var subscriberStatus string
	if err := tx.Get(&subscriberStatus,
		`SELECT status FROM subscribers WHERE id = $1 FOR UPDATE`, subscriberID); err != nil {
		c.log.Printf("error locking bounced subscriber %d: %v", subscriberID, err)
		return err
	}

	var bounceCount int
	if err := tx.Get(&bounceCount,
		`SELECT COUNT(*) FROM bounces WHERE subscriber_id = $1 AND type = $2`,
		subscriberID, recordedType); err != nil {
		c.log.Printf("error counting bounces for subscriber %d: %v", subscriberID, err)
		return err
	}

	if bounceCount >= action.Count {
		switch action.Action {
		case "blocklist":
			if _, err := tx.Exec(`
				UPDATE subscribers
				SET status = 'blocklisted', updated_at = NOW()
				WHERE id = $1 AND status <> 'blocklisted'
			`, subscriberID); err != nil {
				c.log.Printf("error blocklisting bounced subscriber %d: %v", subscriberID, err)
				return err
			}
			c.log.Printf("bounce threshold reached (%d %s bounces); subscriber %d blocklisted",
				bounceCount, recordedType, subscriberID)

		case "unsubscribe":
			if _, err := tx.Exec(`
				UPDATE subscriber_lists
				SET status = 'unsubscribed', updated_at = NOW()
				WHERE subscriber_id = $1 AND status <> 'unsubscribed'
			`, subscriberID); err != nil {
				c.log.Printf("error unsubscribing bounced subscriber %d: %v", subscriberID, err)
				return err
			}
			c.log.Printf("bounce threshold reached (%d %s bounces); subscriber %d unsubscribed",
				bounceCount, recordedType, subscriberID)

		case "delete":
			if _, err := tx.Exec(`DELETE FROM subscribers WHERE id = $1`, subscriberID); err != nil {
				c.log.Printf("error deleting bounced subscriber %d: %v", subscriberID, err)
				return err
			}
			c.log.Printf("bounce threshold reached (%d %s bounces); subscriber %d deleted",
				bounceCount, recordedType, subscriberID)

		case "none", "":
			// Keep all distinct bounce history. Sending suppression is driven
			// by the subscriber/list status rather than deleting events.

		default:
			return echo.NewHTTPError(http.StatusBadRequest,
				c.i18n.Ts("globals.messages.invalidData")+": bounce.action="+action.Action)
		}
	}

	if err := tx.Commit(); err != nil {
		c.log.Printf("error committing bounce threshold transaction: %v", err)
		return err
	}

	return nil
}

// BlocklistBouncedSubscribers blocklists subscribers matching bounce IDs or filters.
func (c *Core) BlocklistBouncedSubscribers(ids []int, campID int, source, typ string, allLists bool, listIDs []int) error {
	if _, err := c.q.BlocklistBouncedSubscribers.Exec(pq.Array(ids), campID, source, typ, allLists, pq.Array(listIDs)); err != nil {
		c.log.Printf("error blocklisting bounced subscribers: %v", err)
		return echo.NewHTTPError(http.StatusInternalServerError, c.i18n.Ts("subscribers.errorBlocklisting", "error", err.Error()))
	}

	return nil
}

// DeleteBounce deletes a bounce record.
func (c *Core) DeleteBounce(id int, allLists bool, listIDs []int) error {
	return c.DeleteBounces([]int{id}, false, 0, "", "", allLists, listIDs)
}

// DeleteBounces deletes bounce records by IDs or filters.
func (c *Core) DeleteBounces(ids []int, all bool, campID int, source, typ string, allLists bool, listIDs []int) error {
	if _, err := c.q.DeleteBounces.Exec(pq.Array(ids), all, campID, source, typ, allLists, pq.Array(listIDs)); err != nil {
		c.log.Printf("error deleting lists: %v", err)
		return echo.NewHTTPError(http.StatusInternalServerError,
			c.i18n.Ts("globals.messages.errorDeleting", "name", "{globals.terms.list}", "error", pqErrMsg(err)))
	}
	return nil
}
