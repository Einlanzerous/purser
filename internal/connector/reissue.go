package connector

import "context"

// Reissuer is implemented by a connector that can hand somebody who already has
// an account a fresh bootstrap credential (SERV-534).
//
// The caller has already established that the account is active on both sides,
// and passes the id it recorded as Input.ExternalID. Reissue makes one mutating
// call. It returns a Result only if the answer shows that very account, active
// before the call and after it; otherwise it returns an error that carries no
// credential.
type Reissuer interface {
	Reissue(ctx context.Context, in Input) (Result, error)
}
