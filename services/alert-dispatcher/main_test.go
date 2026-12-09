package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"testing"
	"time"

	pb_auth "github.com/skni-kod/iot-monitor-backend/internal/proto/auth"
	"github.com/skni-kod/iot-monitor-backend/pkg/logger"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"google.golang.org/grpc"
)

func TestMain(m *testing.M) {
	logger.Init(logger.Config{
		Level:       "info",
		Environment: "development",
		ServiceName: "alert-dispatcher-test",
		OutputPaths: []string{"stdout"},
	})
	os.Exit(m.Run())
}

func TestAlertEventUnmarshaling(t *testing.T) {
	jsonData := `{
		"alert_id": 1,
		"rule_id": 2,
		"user_id": 123,
		"sensor_id": 456,
		"message": "Temperature is too high",
		"value": 35.5,
		"timestamp": "2026-03-31T12:00:00Z"
	}`

	var event AlertEvent
	err := json.Unmarshal([]byte(jsonData), &event)
	assert.NoError(t, err)

	assert.Equal(t, 1, event.AlertID)
	assert.Equal(t, 2, event.RuleID)
	assert.Equal(t, int64(123), event.UserID)
	assert.Equal(t, int64(456), event.SensorID)
	assert.Equal(t, "Temperature is too high", event.Message)
	assert.Equal(t, 35.5, event.Value)
	assert.False(t, event.Timestamp.IsZero())
}

type MockMailer struct {
	mock.Mock
}

func (m *MockMailer) SendAlertEmail(to string, event AlertEvent) error {
	args := m.Called(to, event)
	return args.Error(0)
}

type MockAuthServiceClient struct {
	mock.Mock
	pb_auth.AuthServiceClient
}

func (m *MockAuthServiceClient) GetUser(ctx context.Context, in *pb_auth.GetUserRequest, opts ...grpc.CallOption) (*pb_auth.UserResponse, error) {
	args := m.Called(ctx, in)
	if args.Get(0) == nil {
		return nil, args.Error(1)
	}
	return args.Get(0).(*pb_auth.UserResponse), args.Error(1)
}

func newTestAuth() *MockAuthServiceClient {
	mockAuth := new(MockAuthServiceClient)
	mockAuth.On("GetUser", mock.Anything, &pb_auth.GetUserRequest{Id: 123}).Return(&pb_auth.UserResponse{
		User: &pb_auth.User{Id: 123, Username: "testuser", Email: "test@example.com"},
	}, nil)
	return mockAuth
}

func alertBody(resolved bool) []byte {
	body, _ := json.Marshal(AlertEvent{
		RuleID:     10,
		UserID:     123,
		SensorID:   456,
		Message:    "High Temperature",
		Value:      42.5,
		Timestamp:  time.Now(),
		IsResolved: resolved,
	})
	return body
}

func expectEmail(resolved bool, err error) *MockMailer {
	m := new(MockMailer)
	m.On("SendAlertEmail", "test@example.com", mock.MatchedBy(func(e AlertEvent) bool {
		return e.RuleID == 10 && e.IsResolved == resolved
	})).Return(err).Once()
	return m
}

func TestProcessAlert_CooldownAndResolve(t *testing.T) {
	mockAuth := newTestAuth()
	cooldownPeriod = 1 * time.Hour
	notices = make(map[int]*ruleNotice)

	// 1. First alert is sent.
	m := expectEmail(false, nil)
	processAlert(alertBody(false), mockAuth, m)
	m.AssertExpectations(t)

	// 2. A repeat within the cooldown is suppressed.
	m = new(MockMailer)
	processAlert(alertBody(false), mockAuth, m)
	m.AssertNotCalled(t, "SendAlertEmail", mock.Anything, mock.Anything)

	// 3. The resolution is sent.
	m = expectEmail(true, nil)
	processAlert(alertBody(true), mockAuth, m)
	m.AssertExpectations(t)

	// 4. Re-triggering within the cooldown stays suppressed, so a flapping
	// sensor cannot send an email on every crossing.
	m = new(MockMailer)
	processAlert(alertBody(false), mockAuth, m)
	m.AssertNotCalled(t, "SendAlertEmail", mock.Anything, mock.Anything)

	// 5. Its resolution is skipped as well, since the user was never alerted.
	processAlert(alertBody(true), mockAuth, m)
	m.AssertNotCalled(t, "SendAlertEmail", mock.Anything, mock.Anything)
}

func TestProcessAlert_FailedSendDoesNotStartCooldown(t *testing.T) {
	mockAuth := newTestAuth()
	cooldownPeriod = 1 * time.Hour
	notices = make(map[int]*ruleNotice)

	m := expectEmail(false, errors.New("smtp down"))
	processAlert(alertBody(false), mockAuth, m)
	m.AssertExpectations(t)

	// The next alert is retried instead of being suppressed.
	m = expectEmail(false, nil)
	processAlert(alertBody(false), mockAuth, m)
	m.AssertExpectations(t)
}

func TestProcessAlert_ResolutionWithoutAlertIsSkipped(t *testing.T) {
	mockAuth := newTestAuth()
	notices = make(map[int]*ruleNotice)

	m := new(MockMailer)
	processAlert(alertBody(true), mockAuth, m)
	m.AssertNotCalled(t, "SendAlertEmail", mock.Anything, mock.Anything)
}
