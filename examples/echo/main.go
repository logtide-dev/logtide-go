package main

import (
	"context"
	"log"
	"net/http"
	"os"
	"time"

	"github.com/labstack/echo/v4"
	"github.com/labstack/echo/v4/middleware"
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
		Service: "echo-example",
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

	e := echo.New()
	e.Use(TracingMiddleware()) // outside Recover, so a recovered panic is seen as a 500
	e.Use(middleware.Recover())
	e.Use(LogtideMiddleware(client))

	e.GET("/", func(c echo.Context) error {
		return c.JSON(http.StatusOK, map[string]string{
			"message": "Hello from Echo!",
		})
	})

	e.GET("/user/:id", func(c echo.Context) error {
		userID := c.Param("id")
		client.Info(c.Request().Context(), "Fetching user details", map[string]any{
			"user_id": userID,
		})
		return c.JSON(http.StatusOK, map[string]any{
			"user_id": userID,
			"name":    "Jane Doe",
		})
	})

	e.POST("/login", func(c echo.Context) error {
		type LoginRequest struct {
			Username string `json:"username"`
			Password string `json:"password"`
		}

		var req LoginRequest
		if err := c.Bind(&req); err != nil {
			client.Error(c.Request().Context(), "Invalid login request", map[string]any{
				"error": err.Error(),
			})
			return c.JSON(http.StatusBadRequest, map[string]string{"error": err.Error()})
		}

		client.Info(c.Request().Context(), "User login attempt", map[string]any{
			"username": req.Username,
			"success":  true,
		})
		return c.JSON(http.StatusOK, map[string]any{
			"message": "Login successful",
			"token":   "sample-jwt-token",
		})
	})

	e.GET("/error", func(c echo.Context) error {
		client.Error(c.Request().Context(), "Simulated error endpoint", map[string]any{
			"endpoint": "/error",
			"ip":       c.RealIP(),
		})
		return c.JSON(http.StatusInternalServerError, map[string]string{
			"error": "Internal server error",
		})
	})

	addr := ":" + envOr("PORT", "8080")
	log.Println("Starting Echo server on " + addr)
	if err := e.Start(addr); err != nil && err != http.ErrServerClosed {
		log.Fatalf("Failed to start server: %v", err)
	}
}

// LogtideMiddleware logs each HTTP request to LogTide.
func LogtideMiddleware(client *logtide.Client) echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			start := time.Now()
			handlerErr := next(c)
			duration := time.Since(start)

			statusCode := c.Response().Status
			if handlerErr != nil {
				if he, ok := handlerErr.(*echo.HTTPError); ok {
					statusCode = he.Code
				} else {
					statusCode = http.StatusInternalServerError
				}
			}

			metadata := map[string]any{
				"method":       c.Request().Method,
				"path":         c.Request().URL.Path,
				"status":       statusCode,
				"duration_ms":  duration.Milliseconds(),
				"ip":           c.RealIP(),
				"user_agent":   c.Request().UserAgent(),
				"query_params": c.QueryParams().Encode(),
			}
			if handlerErr != nil {
				metadata["error"] = handlerErr.Error()
			}

			msg := "HTTP request completed"
			switch {
			case statusCode >= 500:
				client.Error(c.Request().Context(), msg, metadata)
			case statusCode >= 400:
				client.Warn(c.Request().Context(), msg, metadata)
			default:
				client.Info(c.Request().Context(), msg, metadata)
			}

			return handlerErr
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
// Echo has matched the route, and logs written with c.Request().Context()
// carry its trace_id and span_id. Register it before middleware.Recover so a
// recovered panic reaches it as an error.
func TracingMiddleware() echo.MiddlewareFunc {
	tracer := otel.Tracer("echo-example")
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			req := c.Request()
			ctx := otel.GetTextMapPropagator().Extract(req.Context(), propagation.HeaderCarrier(req.Header))
			ctx, span := tracer.Start(ctx, req.Method, trace.WithSpanKind(trace.SpanKindServer),
				trace.WithAttributes(
					attribute.String("http.method", req.Method),
					attribute.String("http.target", req.URL.Path),
				))
			defer span.End()
			c.SetRequest(req.WithContext(ctx))

			err := next(c)

			status := c.Response().Status
			if err != nil {
				if he, ok := err.(*echo.HTTPError); ok {
					status = he.Code
				} else {
					status = http.StatusInternalServerError
				}
				span.RecordError(err, trace.WithStackTrace(true))
			}
			if route := c.Path(); route != "" {
				span.SetName(req.Method + " " + route)
				span.SetAttributes(attribute.String("http.route", route))
			}
			span.SetAttributes(attribute.Int("http.status_code", status))
			if status >= 500 {
				msg := http.StatusText(status)
				if err != nil {
					msg = err.Error()
				}
				span.SetStatus(codes.Error, msg)
			}
			return err
		}
	}
}
