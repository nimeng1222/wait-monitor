package public

import (
	"reflect"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestFilterVisibleClientIDs(t *testing.T) {
	clientIDs := []string{"visible-a", "hidden-a", "visible-b", "hidden-b"}
	hiddenMap := map[string]bool{
		"hidden-a": true,
		"hidden-b": true,
	}

	got := filterVisibleClientIDs(clientIDs, hiddenMap)
	want := []string{"visible-a", "visible-b"}

	if !reflect.DeepEqual(got, want) {
		t.Fatalf("unexpected filtered clients: got %v want %v", got, want)
	}
}

func TestRequesterCanViewHiddenClients(t *testing.T) {
	gin.SetMode(gin.TestMode)

	adminCtx, _ := gin.CreateTestContext(nil)
	adminCtx.Set("role", "admin")
	if !requesterCanViewHiddenClients(adminCtx) {
		t.Fatalf("expected admin role to view hidden clients")
	}

	guestCtx, _ := gin.CreateTestContext(nil)
	guestCtx.Set("role", "guest")
	if requesterCanViewHiddenClients(guestCtx) {
		t.Fatalf("expected guest role to be filtered from hidden clients")
	}
}
