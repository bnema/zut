package session

import (
	"context"

	"github.com/bnema/zut/packages/agent/tools"
	"github.com/bnema/zut/packages/core"
)

// RequestPort answers what a session asks the user.
type RequestPort interface {
	AnswerConfirmation(ctx context.Context, reqID string, decision core.ConfirmDecision) error
	AnswerQuestion(ctx context.Context, reqID string, answers []tools.QuestionAnswer) error
	ResolveDeferred(ctx context.Context, id, action string) error
}
