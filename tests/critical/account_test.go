package critical_test

import (
	"testing"

	ck "github.com/open-rails/contentkit"
	"github.com/open-rails/contentkit/content"
)

func readComment(t *testing.T, a *application, item, id string) content.Comment {
	t.Helper()
	comments, err := a.client("").GetContentComments(t.Context(), item, ck.GetContentCommentsQuery{})
	must(t, err)
	for _, comment := range comments {
		if comment.ID == id {
			return comment
		}
	}
	t.Fatalf("comment %s disappeared from its public discussion", id)
	return content.Comment{}
}
