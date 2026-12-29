package invite

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"

	"github.com/Einlanzerous/purser/internal/connector"
	"github.com/Einlanzerous/purser/internal/model"
	"github.com/Einlanzerous/purser/internal/store"
)

// ReissueStore is the extra persistence surface a reissue needs on top of Store.
type ReissueStore interface {
	RecordReissue(ctx context.Context, accountID uuid.UUID, secretHash string) error
}

// ErrReissueRefused reports that a reissue was refused before anything was
// minted: no mutating call was made.
var ErrReissueRefused = errors.New("invite: reissue refused")

// ReissueRequest asks for a fresh credential for one person in one service.
type ReissueRequest struct {
	Email    string
	Service  string
	Delivery model.DeliveryMethod // "" means copy-paste
}

// ReissueResult is a reissue that was delivered, or is ready to be pasted.
type ReissueResult struct {
	Person      model.Person
	ServiceName string
	Delivery    model.DeliveryMethod
	// CredentialBlock is the recipient's message and the only place the
	// plaintext appears. Empty when it was emailed.
	CredentialBlock string
	Delivered       bool // true when an email was actually sent
}

// Reissue hands somebody who is already provisioned a fresh bootstrap
// credential (SERV-534). `invite` cannot: it skips an active account.
//
// Both sides must say the account is active before the mutating call, because
// Catenary's one mint call also reactivates a deactivated person. Purser's row
// is read first, then the connector's read-only Reconcile, and anything short of
// a confirmed yes refuses, a failed or unreadable answer included:
// unverifiable is not absent, and it is not active either.
//
// The command never creates a person, an account or an invite row.
func (s *Service) Reissue(ctx context.Context, req ReissueRequest) (*ReissueResult, error) {
	rstore, ok := s.store.(ReissueStore)
	if !ok {
		return nil, errors.New("invite: the configured store does not support reissuing")
	}
	email, err := NormalizeEmail(req.Email)
	if err != nil {
		return nil, err
	}
	switch req.Delivery {
	case "":
		req.Delivery = model.DeliverCopyPaste
	case model.DeliverCopyPaste:
	case model.DeliverEmail:
		if s.emailer == nil {
			return nil, errors.New("invite: email delivery requested but SMTP is not configured")
		}
	default:
		return nil, fmt.Errorf("invite: unknown delivery method %q (want %s or %s)",
			req.Delivery, model.DeliverCopyPaste, model.DeliverEmail)
	}
	conn, ok := s.registry.Get(req.Service)
	if !ok {
		return nil, unknownServiceError(req.Service, s.registry.Keys())
	}
	reissuer, ok := conn.(connector.Reissuer)
	if !ok {
		return nil, fmt.Errorf("%w: %q cannot reissue: either it has no such operation or its connector is not configured",
			ErrReissueRefused, conn.Key())
	}

	person, err := s.store.PersonByEmail(ctx, email)
	if errors.Is(err, store.ErrNotFound) {
		return nil, fmt.Errorf("%w: %w %q", ErrReissueRefused, ErrPersonNotFound, email)
	}
	if err != nil {
		return nil, err
	}
	svc, err := s.store.ServiceByKey(ctx, conn.Key())
	if err != nil {
		return nil, err
	}
	acct, err := s.store.AccountFor(ctx, person.ID, svc.ID)
	if errors.Is(err, store.ErrNotFound) {
		return nil, fmt.Errorf("%w: Purser records no %s account for %s; use `purser invite`",
			ErrReissueRefused, conn.DisplayName(), email)
	}
	if err != nil {
		return nil, err
	}
	if acct.Status != model.AccountActive {
		return nil, fmt.Errorf("%w: Purser's %s account for %s is %s, not active",
			ErrReissueRefused, conn.DisplayName(), email, acct.Status)
	}

	in := connector.Input{PersonName: person.Name, Email: person.Email, ExternalID: acct.ExternalID}
	upstream, err := conn.Reconcile(ctx, in)
	if err != nil {
		return nil, fmt.Errorf("%w: could not verify the %s account: %w", ErrReissueRefused, conn.DisplayName(), err)
	}
	if !upstream.Exists {
		return nil, fmt.Errorf("%w: %s does not report an active account for %s (deactivated, or none at this address); run `purser audit --email %s`",
			ErrReissueRefused, conn.DisplayName(), email, email)
	}
	// The address can have moved to another account upstream, and a token for
	// that one would enroll this person as somebody else.
	if upstream.ExternalID == "" || upstream.ExternalID != acct.ExternalID {
		return nil, fmt.Errorf("%w: %s resolves %s to a different account than the one Purser recorded",
			ErrReissueRefused, conn.DisplayName(), email)
	}

	// From here an earlier unused invitation may already be replaced, so every
	// error says so.
	const spent = "no token was delivered, and any earlier unused invitation may already be replaced"
	res, err := reissuer.Reissue(ctx, in)
	if err != nil {
		return nil, fmt.Errorf("invite: reissue: %s: %w (run `purser audit --email %s`)", spent, err, email)
	}
	// Recorded before delivery, so a token whose record failed, or whose account
	// stopped being active meanwhile, is never handed out.
	if err := rstore.RecordReissue(ctx, acct.ID, hashSecret(res.Secret)); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, fmt.Errorf("invite: reissue: %s: the account stopped being active during this run", spent)
		}
		return nil, fmt.Errorf("invite: reissue: %s: %w", spent, err)
	}

	out := &ReissueResult{Person: person, ServiceName: conn.DisplayName(), Delivery: req.Delivery}
	block := RenderCredentialBlock(person, []ServiceOutcome{{
		ServiceKey:   conn.Key(),
		DisplayName:  conn.DisplayName(),
		Icon:         conn.Icon(),
		Status:       model.TaskSucceeded,
		Username:     res.Username,
		Secret:       res.Secret,
		SecretLabel:  res.SecretLabel,
		LoginURL:     res.LoginURL,
		Instructions: res.Instructions,
	}}, "")

	if req.Delivery == model.DeliverEmail {
		subject := fmt.Sprintf("Your new %s enrollment token", conn.DisplayName())
		if err := s.emailer.Send(ctx, person.Email, subject, block); err != nil {
			return nil, fmt.Errorf("invite: reissue: the token was minted but the email failed, and any earlier unused invitation is replaced; re-run: %w", err)
		}
		out.Delivered = true
		return out, nil
	}
	out.CredentialBlock = block
	return out, nil
}
