package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"time"

	_ "github.com/lib/pq"
	amqp "github.com/rabbitmq/amqp091-go"
	"go.uber.org/zap"
	"google.golang.org/grpc"

	"github.com/skni-kod/iot-monitor-backend/internal/database"
	pb "github.com/skni-kod/iot-monitor-backend/internal/proto/alert_service"
	"github.com/skni-kod/iot-monitor-backend/pkg/logger"
	"github.com/skni-kod/iot-monitor-backend/services/alert-service/ent"
	"github.com/skni-kod/iot-monitor-backend/services/alert-service/ent/alertrule"
	"github.com/skni-kod/iot-monitor-backend/services/alert-service/handlers"
	"github.com/skni-kod/iot-monitor-backend/services/alert-service/service"
	"github.com/skni-kod/iot-monitor-backend/services/alert-service/storage"
)

type SensorData struct {
	SensorID  int64     `json:"sensor_id"`
	Value     float64   `json:"value"`
	Timestamp time.Time `json:"timestamp"`
}

type AlertEvent struct {
	AlertID    int       `json:"alert_id"`
	RuleID     int       `json:"rule_id"`
	UserID     int64     `json:"user_id"`
	SensorID   int64     `json:"sensor_id"`
	Message    string    `json:"message"`
	Value      float64   `json:"value"`
	Timestamp  time.Time `json:"timestamp"`
	IsResolved bool      `json:"is_resolved"`
}

func getEnvOrFail(key string) string {
	value := os.Getenv(key)
	if value == "" {
		logger.Fatal("Environment variable not set", zap.String("key", key))
	}
	return value
}

func main() {
	environment := os.Getenv("ENVIRONMENT")
	if environment == "" {
		environment = "development"
	}

	logLevel := os.Getenv("LOG_LEVEL")
	if logLevel == "" {
		logLevel = "info"
	}

	err := logger.Init(logger.Config{
		Level:       logLevel,
		Environment: environment,
		OutputPaths: []string{"stdout"},
		ServiceName: "alert-service",
	})
	if err != nil {
		fmt.Printf("Failed to initialize logger: %v\n", err)
		os.Exit(1)
	}
	defer logger.Sync()

	logger.Info("Starting Alert Service",
		zap.String("environment", environment),
		zap.String("log_level", logLevel),
	)

	dbHost := getEnvOrFail("DB_HOST")
	dbPort := getEnvOrFail("DB_PORT")
	dbUser := getEnvOrFail("ALERT_SERVICE_DB_USER")
	dbPass := getEnvOrFail("ALERT_SERVICE_DB_PASSWORD")
	dbName := getEnvOrFail("ALERT_SERVICE_DB_NAME")
	grpcPort := getEnvOrFail("ALERT_SERVICE_GRPC_PORT")

	drv, err := database.NewDriver(dbHost, dbPort, dbUser, dbPass, dbName)
	if err != nil {
		logger.Fatal("failed to create database driver", zap.Error(err))
	}
	client := ent.NewClient(ent.Driver(drv))
	defer client.Close()

	if err := client.Schema.Create(context.Background()); err != nil {
		logger.Fatal("failed creating schema resources", zap.Error(err))
	}
	logger.Info("Database connection established and schema migrated")

	alertStorage := storage.NewAlertStorage(client)
	alertRuleStorage := storage.NewAlertRuleStorage(client)
	alertService := service.NewAlertService(alertStorage)
	alertRuleService := service.NewAlertRuleService(alertRuleStorage)
	handler := handlers.NewAlertGrpcHandler(alertService, alertRuleService)

	lis, err := net.Listen("tcp", ":"+grpcPort)
	if err != nil {
		logger.Fatal("failed to listen", zap.String("port", grpcPort), zap.Error(err))
	}

	s := grpc.NewServer(
		grpc.UnaryInterceptor(logger.UnaryServerInterceptor()),
	)
	pb.RegisterAlertServiceServer(s, handler)

	go func() {
		logger.Info("gRPC server listening", zap.String("port", grpcPort))
		if err := s.Serve(lis); err != nil {
			logger.Fatal("failed to serve gRPC", zap.Error(err))
		}
	}()

	rabbitURL := os.Getenv("RABBITMQ_URL")
	if rabbitURL == "" {
		rabbitURL = "amqp://guest:guest@localhost:5672/"
	}

	conn, err := amqp.Dial(rabbitURL)
	if err != nil {
		logger.Fatal("Failed to connect to RabbitMQ", zap.Error(err))
	}
	defer conn.Close()

	ch, err := conn.Channel()
	if err != nil {
		logger.Fatal("Failed to open a RabbitMQ channel", zap.Error(err))
	}
	defer ch.Close()

	setupRabbitMQ(ch)

	msgs, err := ch.Consume("alert_engine_queue", "", true, false, false, false, nil)
	if err != nil {
		logger.Fatal("Failed to register a consumer", zap.Error(err))
	}

	logger.Info("Alert Service started. Waiting for sensor data...")

	for d := range msgs {
		processMessage(client, ch, d.Body)
	}
}

func setupRabbitMQ(ch *amqp.Channel) {
	err := ch.ExchangeDeclare("readings_exchange", "fanout", true, false, false, false, nil)
	if err != nil {
		logger.Fatal("Failed to declare readings_exchange", zap.Error(err))
	}

	err = ch.ExchangeDeclare("alerts_exchange", "fanout", true, false, false, false, nil)
	if err != nil {
		logger.Fatal("Failed to declare alerts_exchange", zap.Error(err))
	}

	q, err := ch.QueueDeclare("alert_engine_queue", true, false, false, false, nil)
	if err != nil {
		logger.Fatal("Failed to declare alert_engine_queue", zap.Error(err))
	}

	err = ch.QueueBind(q.Name, "", "readings_exchange", false, nil)
	if err != nil {
		logger.Fatal("Failed to bind queue", zap.Error(err))
	}
}

type IMessagePublisher interface {
	PublishWithContext(ctx context.Context, exchange, key string, mandatory, immediate bool, msg amqp.Publishing) error
}

func processMessage(client *ent.Client, ch IMessagePublisher, body []byte) {
	var data SensorData
	if err := json.Unmarshal(body, &data); err != nil {
		logger.Error("Error decoding JSON", zap.Error(err))
		return
	}

	ctx := context.Background()
	rules, err := client.AlertRule.Query().
		Where(alertrule.SensorID(data.SensorID), alertrule.IsEnabled(true)).
		All(ctx)

	if err != nil {
		logger.Error("Error fetching rules", zap.Int64("sensor_id", data.SensorID), zap.Error(err))
		return
	}

	for _, rule := range rules {
		triggered := isTriggered(rule, data.Value)
		// Alert only on transitions; readings that stay above the threshold
		// would otherwise create a new alert every time.
		if triggered == rule.IsTriggered {
			continue
		}

		if triggered {
			savedAlert, err := triggerRule(ctx, client, rule, data.Value)
			if err != nil {
				logger.Error("Failed to save alert to DB", zap.Int("rule_id", rule.ID), zap.Error(err))
				continue
			}
			if savedAlert == nil {
				continue
			}
			logger.Info("Alert triggered",
				zap.Int64("sensor_id", data.SensorID),
				zap.String("rule_name", rule.Name),
				zap.Float64("value", data.Value),
				zap.Float64("threshold", rule.Threshold),
			)
			if ch != nil {
				publishAlert(ch, ctx, savedAlert.ID, rule, data.Value, false)
			}
			continue
		}

		changed, err := setTriggered(ctx, client, rule.ID, false)
		if err != nil {
			logger.Error("Failed to update rule state", zap.Int("rule_id", rule.ID), zap.Error(err))
			continue
		}
		if !changed {
			continue
		}
		logger.Info("Alert resolved",
			zap.Int64("sensor_id", data.SensorID),
			zap.String("rule_name", rule.Name),
			zap.Float64("value", data.Value),
			zap.Float64("threshold", rule.Threshold),
		)
		if ch != nil {
			publishAlert(ch, ctx, 0, rule, data.Value, true)
		}
	}
}

// setTriggered flips the rule's stored state and reports whether this call made
// the change. The conditional update means only one consumer wins a transition.
func setTriggered(ctx context.Context, client *ent.Client, ruleID int, triggered bool) (bool, error) {
	n, err := client.AlertRule.Update().
		Where(alertrule.ID(ruleID), alertrule.IsTriggered(!triggered)).
		SetIsTriggered(triggered).
		Save(ctx)
	return n == 1, err
}

// triggerRule marks the rule as triggered and stores its alert in one
// transaction. It returns a nil alert when another consumer already did so.
func triggerRule(ctx context.Context, client *ent.Client, rule *ent.AlertRule, value float64) (*ent.Alert, error) {
	tx, err := client.Tx(ctx)
	if err != nil {
		return nil, err
	}

	changed, err := setTriggered(ctx, tx.Client(), rule.ID, true)
	if err != nil || !changed {
		_ = tx.Rollback()
		return nil, err
	}

	alert, err := tx.Alert.Create().
		SetRuleID(rule.ID).
		SetUserID(rule.UserID).
		SetValue(value).
		SetMessage(formatAlertMessage(rule.Name, rule.ConditionType, rule.Threshold, value)).
		Save(ctx)
	if err != nil {
		_ = tx.Rollback()
		return nil, err
	}
	return alert, tx.Commit()
}

func formatAlertMessage(ruleName string, _ string, threshold float64, value float64) string {
	return fmt.Sprintf("Alert: The '%s' rule was triggered. Current value: %.2f (Threshold: %.2f)",
		ruleName, value, threshold)
}

// isTriggered supports every condition the frontend offers: GT, LT, GTE, LTE,
// EQ and NEQ. Unknown conditions never trigger.
func isTriggered(rule *ent.AlertRule, value float64) bool {
	switch rule.ConditionType {
	case "GT":
		return value > rule.Threshold
	case "LT":
		return value < rule.Threshold
	case "GTE":
		return value >= rule.Threshold
	case "LTE":
		return value <= rule.Threshold
	case "EQ":
		return value == rule.Threshold
	case "NEQ":
		return value != rule.Threshold
	default:
		return false
	}
}

func publishAlert(ch IMessagePublisher, ctx context.Context, alertID int, rule *ent.AlertRule, val float64, isResolved bool) {
	msgStr := rule.Name + " Alert"
	if isResolved {
		msgStr = rule.Name + " Resolved"
	}
	event := AlertEvent{
		AlertID:    alertID,
		RuleID:     rule.ID,
		UserID:     rule.UserID,
		SensorID:   rule.SensorID,
		Message:    msgStr,
		Value:      val,
		Timestamp:  time.Now(),
		IsResolved: isResolved,
	}
	body, _ := json.Marshal(event)
	err := ch.PublishWithContext(ctx, "alerts_exchange", "", false, false, amqp.Publishing{
		ContentType: "application/json",
		Body:        body,
	})
	if err != nil {
		logger.Error("Failed to publish alert event", zap.Error(err))
	}
}
