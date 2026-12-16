package deals

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/go-crm/services/pkg/database"
	"github.com/jackc/pgx/v5"

	"github.com/go-crm/services/internal/delivery"
	"github.com/go-crm/services/pkg/middleware"
	"github.com/jackc/pgx/v5/pgxpool"
)

var (
	// ErrNotFound means no deal with that id exists.
	ErrNotFound = errors.New("deal not found")
	// ErrRefNotFound means a referenced owner or contact doesn't exist.
	ErrRefNotFound = errors.New("referenced record is not in this organization")
)

// Deal is the module's view of a row, including the denormalized owner and
// contact labels the board renders on each card.
type Deal struct {
	ID          string  `json:"id"`
	Title       string  `json:"title"`
	Description *string `json:"description"`
	Amount      float64 `json:"amount"`
	Stage       string  `json:"stage"`
	OwnerUserID *string `json:"ownerUserId"`
	OwnerName   *string `json:"ownerName"`
	OwnerEmail  *string `json:"ownerEmail"`
	ContactID   *string `json:"contactId"`
	ContactName *string `json:"contactName"`
	AccountID   *string `json:"accountId"`
	// The client's name, denormalized so a card can fall back to it when the
	// deal has no title of its own.
	AccountName *string `json:"accountName"`
	// The lead this deal was converted from. Read and written: it used to be set
	// on create and never selected or updated, so the edit form showed it empty
	// and saving silently dropped the link.
	LeadID   *string `json:"leadId"`
	LeadName *string `json:"leadName"`
	// What is being deployed on this deal. Free text for products and location:
	// the catalogue is not modelled, and a site list is rarely one tidy value.
	TotalCameras *int    `json:"totalCameras"`
	Location     *string `json:"location"`
	// LocationIDs are the company sites this deal delivers to. Location above
	// holds their names joined with "; ", kept in step by the writes below —
	// it is what the quote builder, the delivery sync and the sheet importer
	// all read, so it cannot be allowed to go stale.
	LocationIDs       []string   `json:"locationIds"`
	Products          *string    `json:"products"`
	ExpectedCloseDate *time.Time `json:"expectedCloseDate"`
	IsStarred         bool       `json:"isStarred"`
	Position          float64    `json:"position"`
	Remark            *string    `json:"remark"`
	CreatedAt         time.Time  `json:"createdAt"`
	UpdatedAt         time.Time  `json:"updatedAt"`
}

type store struct {
	pool *pgxpool.Pool
}

// Deal ordering persists per stage via deals.is_starred (priority floats to the
// top) and deals.position (manual order within each priority group).
const dealColumns = `
	d.id::text, d.title,
	d.notes                    AS description,
	d.amount::float8, d.stage,
	d.owner_id::text           AS owner_user_id,
	p.full_name                AS owner_name,
	NULL::text                 AS owner_email,
	d.primary_contact_id::text AS contact_id,
	NULLIF(concat_ws(' ', c.first_name, c.last_name), ''),
	d.account_id::text         AS account_id,
	a.name                     AS account_name,
	d.lead_id::text            AS lead_id,
	l.contact_name             AS lead_name,
	d.total_cameras, d.location, d.products,
	-- The sites this deal delivers to, in the order they were picked. An array
	-- rather than a join, so one deal stays one row.
	COALESCE((SELECT array_agg(dl.location_id::text ORDER BY dl.position, dl.created_at)
	            FROM deal_locations dl WHERE dl.deal_id = d.id), '{}') AS location_ids,
	d.expected_close_date,
	d.is_starred,
	d.position::float8,
	d.created_at, d.updated_at`

const dealFrom = `
	FROM deals d
	LEFT JOIN profiles p ON p.id = d.owner_id
	LEFT JOIN contacts c ON c.id = d.primary_contact_id
	LEFT JOIN leads    l ON l.id = d.lead_id
	LEFT JOIN accounts a ON a.id = d.account_id `

func (s *store) board(ctx context.Context, _ string, limit int) ([]Deal, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT `+dealColumns+dealFrom+
			`WHERE d.deleted_at IS NULL
			 ORDER BY d.stage, d.is_starred DESC, d.position ASC, d.created_at ASC, d.id ASC
			 LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]Deal, 0, 64)
	for rows.Next() {
		d, err := scanDeal(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

func (s *store) get(ctx context.Context, _ string, id string) (Deal, error) {
	return scanDeal(s.pool.QueryRow(ctx,
		`SELECT `+dealColumns+dealFrom+`WHERE d.id = $1 AND d.deleted_at IS NULL`, id))
}

// create adds the deal to its stage. The account link is account_id: an account
// is a company in this schema, so the accountId the client sends is stored
// there.
func (s *store) create(ctx context.Context, orgID string, in Input) (Deal, error) {
	var id string
	err := s.pool.QueryRow(ctx,
		`INSERT INTO deals
		   (title, notes, amount, stage, owner_id, primary_contact_id,
		    account_id, lead_id, expected_close_date,
		    total_cameras, location, products, is_starred, position)
		 VALUES (
		    $1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12,
		    COALESCE($13, false),
		    COALESCE((SELECT MAX(position) FROM deals WHERE stage = $4 AND deleted_at IS NULL), 0) + 1000
		 )
		 RETURNING id::text`,
		in.Title, in.Description, in.Amount, in.Stage, in.OwnerUserID,
		in.ContactID, in.AccountID, in.LeadID, in.ExpectedCloseDate,
		in.TotalCameras, in.Location, in.Products, in.IsStarred,
	).Scan(&id)
	if err != nil {
		return Deal{}, translate(err)
	}
	if err := s.setLocations(ctx, id, in.LocationIDs, in.Location); err != nil {
		return Deal{}, err
	}
	d, err := s.get(ctx, orgID, id)
	if err != nil {
		return Deal{}, err
	}
	s.markLeadConverted(ctx, in.LeadID)
	return d, s.syncDelivery(ctx, orgID, d)
}

// setLocations replaces a deal's sites and rewrites deals.location to match.
//
// The text column is not a cache that can be allowed to drift: the quote
// builder reads it to write "Deployment Site / Location:" into a quote, the
// delivery tracker syncs from it, and the sheet importer writes it. So the
// names are joined here, in the same transaction that sets the links, using
// "; " — the separator the operations sheet already used for multi-site deals.
//
// When no sites are chosen the caller's own text is kept, which is what makes
// the picker's "Other" escape hatch work: a site nobody has recorded yet is
// still a site, and it belongs in the column rather than in the notes.
func (s *store) setLocations(ctx context.Context, dealID string, ids []string, fallback *string) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx,
		`DELETE FROM deal_locations WHERE deal_id = $1`, dealID); err != nil {
		return err
	}

	if len(ids) > 0 {
		if _, err := tx.Exec(ctx,
			`INSERT INTO deal_locations (deal_id, location_id, position)
			 SELECT $1, v.id::uuid, v.ord - 1
			   FROM unnest($2::text[]) WITH ORDINALITY AS v(id, ord)
			  WHERE EXISTS (SELECT 1 FROM account_locations l WHERE l.id = v.id::uuid)
			 ON CONFLICT DO NOTHING`, dealID, ids); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx,
			`UPDATE deals d
			    SET location = COALESCE((
			          SELECT string_agg(l.name, '; ' ORDER BY dl.position, dl.created_at)
			            FROM deal_locations dl
			            JOIN account_locations l ON l.id = dl.location_id
			           WHERE dl.deal_id = d.id), d.location)
			  WHERE d.id = $1`, dealID); err != nil {
			return err
		}
	} else if fallback != nil {
		if _, err := tx.Exec(ctx,
			`UPDATE deals SET location = $2 WHERE id = $1`, dealID, *fallback); err != nil {
			return err
		}
	}

	return tx.Commit(ctx)
}

// markLeadConverted moves a linked lead to the converted stage.
//
// Attaching a lead to a deal is the lead becoming a deal, whichever screen it
// happened on. Only the Convert action used to say so, which left the list with
// two disagreeing answers to "is this converted?": the stage pill and the tab
// counts read the lead's own status, while the deal link, the dialog's
// Converted banner and the delete warning read "does a deal point at this
// lead?". A deal created from the board satisfied the second and not the first,
// so the lead sat at New while the rest of the screen called it converted, and
// the Converted tab's count disagreed with the rows that looked converted.
//
// Best-effort on purpose: the deal is already written, and failing the request
// now would report a deal that exists as an error. A lead left behind shows the
// old mismatch, which the backfill in migration 000022 clears, rather than
// costing someone the deal they just created.
func (s *store) markLeadConverted(ctx context.Context, leadID *string) {
	if leadID == nil || strings.TrimSpace(*leadID) == "" {
		return
	}
	_, _ = s.pool.Exec(ctx,
		`UPDATE leads
		    SET status = 'converted', next_follow_up_date = NULL, updated_at = now()
		  WHERE id = $1 AND deleted_at IS NULL AND status <> 'converted'`,
		*leadID)
}

func (s *store) update(ctx context.Context, orgID, id string, in Input) (Deal, error) {
	tag, err := s.pool.Exec(ctx,
		`UPDATE deals
		 SET title = $2, notes = $3, amount = $4, stage = $5,
		     owner_id = $6, primary_contact_id = $7, account_id = $8,
		     expected_close_date = $9, total_cameras = $10, location = $11,
		     products = $12, lead_id = $13,
		     is_starred = COALESCE($14, is_starred),
		     updated_at = now()
		 WHERE id = $1 AND deleted_at IS NULL`,
		id, in.Title, in.Description, in.Amount, in.Stage,
		in.OwnerUserID, in.ContactID, in.AccountID, in.ExpectedCloseDate,
		in.TotalCameras, in.Location, in.Products, in.LeadID, in.IsStarred)
	if err != nil {
		return Deal{}, translate(err)
	}
	if tag.RowsAffected() == 0 {
		return Deal{}, ErrNotFound
	}
	if err := s.setLocations(ctx, id, in.LocationIDs, in.Location); err != nil {
		return Deal{}, err
	}
	d, err := s.get(ctx, orgID, id)
	if err != nil {
		return Deal{}, err
	}
	s.markLeadConverted(ctx, in.LeadID)
	return d, s.syncDelivery(ctx, orgID, d)
}

// delete retires a deal rather than erasing it.
//
// A hard delete could not work: quotes, calendar events and slack_channels all
// reference deals with no ON DELETE clause, so Postgres refused the delete for
// any deal that had ever been quoted — and the violation surfaced as "that owner
// or contact is not part of your organization", which explains nothing.
//
// Soft delete is also the honest model. A quote or invoice raised from a deal is
// a financial record; it must keep pointing at where it came from. Every read in
// this module already filters deleted_at, so a retired deal leaves the board.
//
// The tracker row is unlinked in the same transaction rather than left behind.
// A row still pointing at a retired deal reads as linked to every query that
// only checks deal_id, while the joins that do filter deleted_at return no title
// and no stage — so the grid drew a deal column that was neither empty nor
// filled in. Unlinking keeps the row (the installation is still real) and makes
// it adoptable again by whatever deal replaces this one.
func (s *store) delete(ctx context.Context, _ string, id string) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	tag, err := tx.Exec(ctx,
		`UPDATE deals SET deleted_at = now(), updated_at = now()
		  WHERE id = $1 AND deleted_at IS NULL`, id)
	if err != nil {
		return translate(err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}

	if err := delivery.UnlinkDeal(ctx, tx, id); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// setStarred marks or unmarks a deal as a priority card without altering its
// underlying position, so unstarring drops it back to where it lived.
func (s *store) setStarred(ctx context.Context, orgID, id string, starred bool) (Deal, error) {
	tag, err := s.pool.Exec(ctx,
		`UPDATE deals
		    SET is_starred = $2, updated_at = now()
		  WHERE id = $1 AND deleted_at IS NULL`,
		id, starred)
	if err != nil {
		return Deal{}, translate(err)
	}
	if tag.RowsAffected() == 0 {
		return Deal{}, ErrNotFound
	}
	return s.get(ctx, orgID, id)
}

// insertIDAt inserts id into siblings at index, clamping to [0, len(siblings)]
// and treating negative index as "append at end".
func insertIDAt(siblings []string, id string, index int) []string {
	pos := index
	if pos < 0 || pos > len(siblings) {
		pos = len(siblings)
	}
	out := make([]string, 0, len(siblings)+1)
	out = append(out, siblings[:pos]...)
	out = append(out, id)
	out = append(out, siblings[pos:]...)
	return out
}

// move changes a deal's column and/or its position within its priority tier.
// Starred deals stay above unstarred deals in the target column; index is the
// 0-based slot in the full column and is clamped to the card's own tier.
func (s *store) move(ctx context.Context, orgID, id, stage string, index int) (Deal, string, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return Deal{}, "", err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var previous string
	var isStarred bool
	err = tx.QueryRow(ctx,
		`SELECT stage, is_starred FROM deals WHERE id = $1 AND deleted_at IS NULL FOR UPDATE`,
		id).Scan(&previous, &isStarred)
	if errors.Is(err, pgx.ErrNoRows) {
		return Deal{}, "", ErrNotFound
	}
	if err != nil {
		return Deal{}, "", translate(err)
	}

	var starredCount int
	if !isStarred {
		if err := tx.QueryRow(ctx,
			`SELECT count(*) FROM deals WHERE stage = $1 AND deleted_at IS NULL AND is_starred = true AND id <> $2`,
			stage, id).Scan(&starredCount); err != nil {
			return Deal{}, "", err
		}
	}

	rows, err := tx.Query(ctx,
		`SELECT id::text
		   FROM deals
		  WHERE stage = $1 AND deleted_at IS NULL AND is_starred = $2 AND id <> $3
		  ORDER BY position ASC, created_at ASC, id ASC`,
		stage, isStarred, id)
	if err != nil {
		return Deal{}, "", err
	}
	siblings := make([]string, 0, 32)
	for rows.Next() {
		var sibID string
		if err := rows.Scan(&sibID); err != nil {
			rows.Close()
			return Deal{}, "", err
		}
		siblings = append(siblings, sibID)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return Deal{}, "", err
	}
	rows.Close()

	tierIndex := index
	if index < 0 {
		tierIndex = len(siblings)
	} else if !isStarred {
		tierIndex = index - starredCount
		if tierIndex < 0 {
			tierIndex = 0
		}
	}

	ordered := insertIDAt(siblings, id, tierIndex)
	if _, err := tx.Exec(ctx,
		`WITH ordered AS (
		     SELECT v.id::uuid AS id, (v.ord * 1000)::double precision AS pos
		       FROM unnest($1::text[]) WITH ORDINALITY AS v(id, ord)
		 )
		 UPDATE deals d
		    SET stage = $2,
		        position = ordered.pos,
		        updated_at = CASE WHEN d.id = $3::uuid THEN now() ELSE d.updated_at END
		   FROM ordered
		  WHERE d.id = ordered.id`,
		ordered, stage, id); err != nil {
		return Deal{}, "", translate(err)
	}

	if err := tx.Commit(ctx); err != nil {
		return Deal{}, "", err
	}

	d, err := s.get(ctx, orgID, id)
	if err != nil {
		return Deal{}, "", err
	}
	if previous == stage {
		return d, previous, nil
	}
	// Dragging a card into Delivery is the gesture that puts it on the tracker.
	return d, previous, s.syncDelivery(ctx, orgID, d)
}

// leadBelongsToAccount reports whether a lead is filed under the given account.
//
// A lead with no account at all passes: those are leads captured before the
// company record existed, and refusing to attach one would block the ordinary
// convert-a-lead-into-a-deal path.
func (s *store) leadBelongsToAccount(ctx context.Context, leadID, accountID string) (bool, error) {
	var ok bool
	err := s.pool.QueryRow(ctx,
		`SELECT l.account_id IS NULL OR l.account_id = $2
		   FROM leads l WHERE l.id = $1 AND l.deleted_at IS NULL`,
		leadID, accountID).Scan(&ok)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if database.IsInvalidTextRepr(err) {
		return false, nil
	}
	return ok, err
}

// syncDelivery keeps the tracker in step with a deal that has just been written.
//
// Two things happen here, in this order: the deal gets its tracker row (created,
// or adopted from a matching unlinked one), and then the shared columns —
// products, location, cameras, and now the stage — are pushed onto it.
//
// The row is ensured at every stage, not just delivery. That is what makes the
// tracker's "Current Stage(s)" column a live mirror of the board: a column that
// only started tracking once a deal was already being installed would be blank
// for the part of the pipeline anyone actually wants to watch.
//
// Failures are returned rather than swallowed: a deal whose tracker row silently
// failed to appear is exactly the kind of gap this linking was asked for.
// The acting user is read from the request context rather than threaded through
// Create/Update/Move: it is only needed for the tracker's created_by/updated_by
// audit columns, and adding a parameter to every signature between the handler
// and here would be a lot of churn for that. A background caller with no user on
// the context records NULL, which is accurate.
func (s *store) syncDelivery(ctx context.Context, orgID string, d Deal) error {
	userID := middleware.UserID(ctx)
	if _, err := delivery.EnsureRowForDeal(ctx, s.pool, orgID, d.ID, userID); err != nil {
		return err
	}
	return delivery.SyncFromDeal(ctx, s.pool, d.ID, delivery.DealFields{
		Products:     d.Products,
		Location:     d.Location,
		TotalCameras: d.TotalCameras,
		Stage:        &d.Stage,
	})
}

// refInOrg checks a client-supplied foreign key. Single-tenant here, so
// existence is the only thing left to verify.
func (s *store) refInOrg(ctx context.Context, table, _, id string) (bool, error) {
	if table == "users" || table == "profiles" {
		var exists bool
		err := s.pool.QueryRow(ctx,
			`SELECT EXISTS (SELECT 1 FROM users WHERE id = $1) OR EXISTS (SELECT 1 FROM profiles WHERE id = $1)`, id).Scan(&exists)
		if err != nil {
			if database.IsInvalidTextRepr(err) {
				return false, nil
			}
			return false, err
		}
		return exists, nil
	}
	var exists bool
	err := s.pool.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM `+table+` WHERE id = $1)`, id).Scan(&exists)
	if err != nil {
		if database.IsInvalidTextRepr(err) {
			return false, nil
		}
		return false, err
	}
	return exists, nil
}

// Stats backs the dashboard: per-stage counts and amounts in one pass.
type Stats struct {
	Stage  string  `json:"stage"`
	Count  int     `json:"count"`
	Amount float64 `json:"amount"`
}

func (s *store) stats(ctx context.Context, _ string) ([]Stats, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT stage, count(*), COALESCE(sum(amount), 0)::float8
		 FROM deals WHERE deleted_at IS NULL GROUP BY stage`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]Stats, 0, len(Stages))
	for rows.Next() {
		var st Stats
		if err := rows.Scan(&st.Stage, &st.Count, &st.Amount); err != nil {
			return nil, err
		}
		out = append(out, st)
	}
	return out, rows.Err()
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanDeal(row rowScanner) (Deal, error) {
	var d Deal
	err := row.Scan(
		&d.ID, &d.Title, &d.Description, &d.Amount, &d.Stage,
		&d.OwnerUserID, &d.OwnerName, &d.OwnerEmail,
		&d.ContactID, &d.ContactName,
		&d.AccountID, &d.AccountName, &d.LeadID, &d.LeadName, &d.TotalCameras, &d.Location, &d.Products, &d.LocationIDs,
		&d.ExpectedCloseDate, &d.IsStarred, &d.Position, &d.CreatedAt, &d.UpdatedAt)
	if err != nil {
		return Deal{}, translate(err)
	}
	d.Remark = d.Description
	return d, nil
}

// translate maps pgx/Postgres failures onto the module's domain errors.
func translate(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, pgx.ErrNoRows), database.IsInvalidTextRepr(err):
		return ErrNotFound
	case database.IsForeignKeyViolation(err):
		return ErrRefNotFound
	case database.IsCheckViolation(err):
		// Only the stage CHECK can fire here; the service validates stages
		// first, so this is the belt to that braces.
		return ErrNotFound
	default:
		return err
	}
}
