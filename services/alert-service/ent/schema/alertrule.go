package schema

import (
	"time"

	"entgo.io/ent"
	"entgo.io/ent/schema/edge"
	"entgo.io/ent/schema/field"
)

type AlertRule struct {
	ent.Schema
}

func (AlertRule) Fields() []ent.Field {
	return []ent.Field{
		field.String("name").NotEmpty(),
		field.Int64("user_id"),
		field.Int64("sensor_id"),
		field.String("condition_type").Default("GT"),
		field.Float("threshold"),
		field.String("description").Optional(),
		field.Bool("is_enabled").Default(true),
		// is_triggered records whether the last reading breached the rule, so
		// alerts and resolutions fire only on transitions, across restarts and
		// replicas.
		field.Bool("is_triggered").Default(false),
		field.Time("created_at").Default(time.Now),
	}
}

func (AlertRule) Edges() []ent.Edge {
	return []ent.Edge{
		edge.To("alerts", Alert.Type),
	}
}
