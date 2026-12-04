package service

import (
	"testing"
	"time"

	"github.com/fan/controlhub/internal/model"
)

// Legal deployment event IDs may contain the payload separator; signing must
// never reject a receipt the model already accepts.
func TestCaptureTokenAcceptsDottedDeploymentEvents(t *testing.T) {
	for _, eventID := range []string{"release-1.2.3", "orders-2026.12.03.1", "a.b.c.d.e.f"} {
		t.Run(eventID, func(t *testing.T) {
			receipt := model.DeploymentReceipt{EventID: eventID, ServiceID: 101, EnvironmentID: 2,
				DeployedAt: time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC),
				SourceURL:  "https://github.com/Fanduzi/ControlHub-Backend/commit/eb9e3da02379885db49567bc36bc7ffb82adb9c4"}
			if err := receipt.Validate(receipt.DeployedAt.Add(time.Hour)); err != nil {
				t.Fatalf("the model must accept this event ID: %v", err)
			}
			deployments, _ := newRunTestService(t, nil)
			reviewed, err := deployments.InvestigateService(t.Context(), 101, "orders-1")
			if err != nil {
				t.Fatal(err)
			}
			// Re-sign the same review under the dotted ID the model accepts.
			reviewed.Selected.EventID = eventID
			digest, err := captureDigest(reviewed)
			if err != nil {
				t.Fatal(err)
			}
			token, err := deployments.signCapture(101, eventID, digest, deployments.clock.Now().UTC())
			if err != nil {
				t.Fatal(err)
			}
			if err := deployments.verifyCapture(token, 101, reviewed, deployments.clock.Now().UTC()); err != nil {
				t.Fatalf("a legal event ID must verify: %v", err)
			}
		})
	}
}
