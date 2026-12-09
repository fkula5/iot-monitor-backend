package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/skni-kod/iot-monitor-backend/pkg/logger"
	"github.com/skni-kod/iot-monitor-backend/services/alert-service/ent"
	"github.com/skni-kod/iot-monitor-backend/services/alert-service/ent/enttest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	_ "modernc.org/sqlite"
)

type MockPublisher struct {
	mock.Mock
}

func (m *MockPublisher) PublishWithContext(ctx context.Context, exchange, key string, mandatory, immediate bool, msg amqp.Publishing) error {
	args := m.Called(ctx, exchange, key, mandatory, immediate, msg)
	return args.Error(0)
}

func TestMain(m *testing.M) {
	logger.Init(logger.Config{
		Level:       "info",
		Environment: "development",
		ServiceName: "alert-service-test",
		OutputPaths: []string{"stdout"},
	})
	m.Run()
}

func TestIsTriggered(t *testing.T) {
	tests := []struct {
		name          string
		conditionType string
		threshold     float64
		value         float64
		expected      bool
	}{
		{"GT Triggered", "GT", 25.0, 26.0, true},
		{"GT Not Triggered", "GT", 25.0, 24.0, false},
		{"LT Triggered", "LT", 10.0, 5.0, true},
		{"LT Not Triggered", "LT", 10.0, 15.0, false},
		{"GTE Triggered On Equal", "GTE", 25.0, 25.0, true},
		{"GTE Not Triggered", "GTE", 25.0, 24.9, false},
		{"LTE Triggered On Equal", "LTE", 10.0, 10.0, true},
		{"LTE Not Triggered", "LTE", 10.0, 10.1, false},
		{"EQ Triggered", "EQ", 1.0, 1.0, true},
		{"EQ Not Triggered", "EQ", 1.0, 0.0, false},
		{"NEQ Triggered", "NEQ", 1.0, 0.0, true},
		{"NEQ Not Triggered", "NEQ", 1.0, 1.0, false},
		{"Unknown Condition", "XYZ", 1.0, 100.0, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rule := &ent.AlertRule{
				ConditionType: tt.conditionType,
				Threshold:     tt.threshold,
			}
			result := isTriggered(rule, tt.value)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestFormatAlertMessage(t *testing.T) {
	tests := []struct {
		name          string
		ruleName      string
		conditionType string
		threshold     float64
		value         float64
		expected      string
	}{
		{
			name:          "GT triggered",
			ruleName:      "High Temp",
			conditionType: "GT",
			threshold:     30.0,
			value:         35.5,
			expected:      "Alert: The 'High Temp' rule was triggered. Current value: 35.50 (Threshold: 30.00)",
		},
		{
			name:          "LT triggered",
			ruleName:      "Low Humidity",
			conditionType: "LT",
			threshold:     20.0,
			value:         15.2,
			expected:      "Alert: The 'Low Humidity' rule was triggered. Current value: 15.20 (Threshold: 20.00)",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := formatAlertMessage(tt.ruleName, tt.conditionType, tt.threshold, tt.value)
			if got != tt.expected {
				t.Errorf("formatAlertMessage() = %v, want %v", got, tt.expected)
			}
		})
	}
}

func TestProcessMessage(t *testing.T) {
	db, err := sql.Open("sqlite", "file:ent?mode=memory&cache=shared&_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatalf("failed opening connection to sqlite: %v", err)
	}
	drv := entsql.OpenDB(dialect.SQLite, db)
	client := enttest.NewClient(t, enttest.WithOptions(ent.Driver(drv)))
	defer client.Close()

	ctx := context.Background()

	_, err = client.AlertRule.Create().
		SetName("Temp Alert").
		SetSensorID(1).
		SetConditionType("GT").
		SetThreshold(30.0).
		SetUserID(100).
		SetIsEnabled(true).
		Save(ctx)
	assert.NoError(t, err)

	resolvedEvent := func(want bool) interface{} {
		return mock.MatchedBy(func(p amqp.Publishing) bool {
			var event AlertEvent
			json.Unmarshal(p.Body, &event)
			return event.SensorID == 1 && event.IsResolved == want
		})
	}
	send := func(pub IMessagePublisher, value float64) {
		body, _ := json.Marshal(SensorData{SensorID: 1, Value: value, Timestamp: time.Now()})
		processMessage(client, pub, body)
	}

	t.Run("Does Not Trigger Below Threshold", func(t *testing.T) {
		mockPub := new(MockPublisher)
		send(mockPub, 25.0)

		count, _ := client.Alert.Query().Count(ctx)
		assert.Equal(t, 0, count)
		mockPub.AssertNotCalled(t, "PublishWithContext", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything)
	})

	t.Run("Triggers and Saves Alert", func(t *testing.T) {
		mockPub := new(MockPublisher)
		mockPub.On("PublishWithContext", mock.Anything, "alerts_exchange", "", false, false, resolvedEvent(false)).Return(nil).Once()

		send(mockPub, 35.0)

		alerts, err := client.Alert.Query().All(ctx)
		assert.NoError(t, err)
		assert.Len(t, alerts, 1)
		assert.Equal(t, 35.0, alerts[0].Value)
		assert.Contains(t, alerts[0].Message, "Temp Alert")
		mockPub.AssertExpectations(t)
	})

	t.Run("Does Not Repeat While Above Threshold", func(t *testing.T) {
		// The triggered state is stored on the rule, so it also survives a
		// restart of the service.
		mockPub := new(MockPublisher)
		send(mockPub, 36.0)
		send(mockPub, 40.0)

		count, _ := client.Alert.Query().Count(ctx)
		assert.Equal(t, 1, count)
		mockPub.AssertNotCalled(t, "PublishWithContext", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything)
	})

	t.Run("Transition from Triggered to Resolved", func(t *testing.T) {
		mockPub := new(MockPublisher)
		mockPub.On("PublishWithContext", mock.Anything, "alerts_exchange", "", false, false, resolvedEvent(true)).Return(nil).Once()

		send(mockPub, 25.0)
		send(mockPub, 24.0)

		mockPub.AssertExpectations(t)
		rule, err := client.AlertRule.Query().Only(ctx)
		assert.NoError(t, err)
		assert.False(t, rule.IsTriggered)
	})
}
