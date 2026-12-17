package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"time"

	"github.com/gin-gonic/gin"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"

	logtide "github.com/logtide-dev/logtide-sdk-go"
	"github.com/logtide-dev/logtide-sdk-go/integrations/otelexport"
)

func main() {
	// Initialize LogTide.
	flush := logtide.Init(logtide.ClientOptions{
		DSN:     envOr("LOGTIDE_DSN", "https://lp_your_api_key_here@api.logtide.dev"),
		Service: "gin-example",
	})
	defer flush()

	client := logtide.CurrentHub().Client()

	// One call: OpenTelemetry provider exporting traces to LogTide, using the
	// DSN and service of the client above. Registers the global provider and
	// the W3C propagator.
	tp, err := otelexport.ConfigureTracing(otelexport.TracingOptions{})
	if err != nil {
		log.Fatalf("Failed to configure tracing: %v", err)
	}
	defer tp.Shutdown(context.Background())

	r := gin.Default()
	r.Use(TracingMiddleware())
	r.Use(LogtideMiddleware(client))

	r.GET("/", func(c *gin.Context) {
		c.JSON(200, gin.H{"message": "Hello from Gin!"})
	})

	r.GET("/user/:id", func(c *gin.Context) {
		userID := c.Param("id")
		client.Info(c.Request.Context(), "Fetching user details", map[string]any{
			"user_id": userID,
		})
		c.JSON(200, gin.H{"user_id": userID, "name": "John Doe"})
	})

	r.POST("/login", func(c *gin.Context) {
		var body struct {
			Username string `json:"username" binding:"required"`
			Password string `json:"password" binding:"required"`
		}

		if err := c.ShouldBindJSON(&body); err != nil {
			client.Error(c.Request.Context(), "Invalid login request", map[string]any{
				"error": err.Error(),
			})
			c.JSON(400, gin.H{"error": err.Error()})
			return
		}

		client.Info(c.Request.Context(), "User login attempt", map[string]any{
			"username": body.Username,
			"success":  true,
		})
		c.JSON(200, gin.H{
			"message": "Login successful",
			"token":   "sample-jwt-token",
		})
	})

	r.GET("/error", func(c *gin.Context) {
		client.Error(c.Request.Context(), "Simulated error endpoint", map[string]any{
			"endpoint": "/error",
			"ip":       c.ClientIP(),
		})
		c.JSON(500, gin.H{"error": "Internal server error"})
	})

	addr := ":" + envOr("PORT", "8080")
	log.Println("Starting Gin server on " + addr)
	if err := r.Run(addr); err != nil {
		log.Fatalf("Failed to start server: %v", err)
	}
}

// LogtideMiddleware logs each HTTP request to LogTide.
func LogtideMiddleware(client *logtide.Client) gin.HandlerFunc {
	return func(c *gin.Context) {
		start := time.Now()
		c.Next()
		duration := time.Since(start)

		statusCode := c.Writer.Status()
		metadata := map[string]any{
			"method":       c.Request.Method,
			"path":         c.Request.URL.Path,
			"status":       statusCode,
			"duration_ms":  duration.Milliseconds(),
			"ip":           c.ClientIP(),
			"user_agent":   c.Request.UserAgent(),
			"query_params": c.Request.URL.RawQuery,
		}
		if len(c.Errors) > 0 {
			metadata["errors"] = c.Errors.String()
		}

		msg := "HTTP request completed"
		switch {
		case statusCode >= 500:
			client.Error(c.Request.Context(), msg, metadata)
		case statusCode >= 400:
			client.Warn(c.Request.Context(), msg, metadata)
		default:
			client.Info(c.Request.Context(), msg, metadata)
		}
	}
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// TracingMiddleware starts a SERVER span per request through the global
// OpenTelemetry tracer. The span is named "{METHOD} {route template}" once
// Gin has matched the route, and logs written with c.Request.Context() carry
// its trace_id and span_id.
func TracingMiddleware() gin.HandlerFunc {
	tracer := otel.Tracer("gin-example")
	return func(c *gin.Context) {
		ctx := otel.GetTextMapPropagator().Extract(c.Request.Context(), propagation.HeaderCarrier(c.Request.Header))
		ctx, span := tracer.Start(ctx, c.Request.Method, trace.WithSpanKind(trace.SpanKindServer),
			trace.WithAttributes(
				attribute.String("http.method", c.Request.Method),
				attribute.String("http.target", c.Request.URL.Path),
			))
		c.Request = c.Request.WithContext(ctx)

		defer func() {
			rec := recover()
			status := c.Writer.Status()
			if rec != nil {
				status = 500
				span.RecordError(fmt.Errorf("%v", rec), trace.WithStackTrace(true))
				span.SetStatus(codes.Error, fmt.Sprint(rec))
			}
			if route := c.FullPath(); route != "" {
				span.SetName(c.Request.Method + " " + route)
				span.SetAttributes(attribute.String("http.route", route))
			}
			span.SetAttributes(attribute.Int("http.status_code", status))
			if status >= 500 && rec == nil {
				span.SetStatus(codes.Error, "server error")
			}
			span.End()
			if rec != nil {
				panic(rec)
			}
		}()
		c.Next()
	}
}
