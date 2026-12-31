package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"strconv"
	"syscall"

	"go.viam.com/rdk/components/generic"
	"go.viam.com/rdk/logging"

	"github.com/erh/viam-chartplotter"
)

func main() {
	err := realMain()
	if err != nil {
		panic(err)
	}
}

func realMain() error {
	ctx := context.Background()
	logger := logging.NewLogger("cmd-run")

	fs, err := vc.DistFS()
	if err != nil {
		return err
	}

	mongoURI := os.Getenv("MONGO_URI")
	// PORT lets a second instance run alongside one already on 8888 — handy for
	// comparing a Mongo-backed server with a proxying one.
	port := 8888
	if p := os.Getenv("PORT"); p != "" {
		n, err := strconv.Atoi(p)
		if err != nil {
			return fmt.Errorf("bad PORT %q: %w", p, err)
		}
		port = n
	}
	ws, err := vc.StartChartplotterServer(generic.Named("foo"), fs, logger, port, "", 0, 6, 0, "",
		mongoURI, "osm", "features", vc.ResolveTileServerBaseURL("", mongoURI), false, os.Getenv("ESTIMATED_DEPTH_DIR"), nil)
	if err != nil {
		return err
	}
	defer ws.Close(ctx)

	// Block until Ctrl+C / SIGTERM. The previous behaviour was a 60-second
	// timer, which silently killed the server right when you started panning
	// around the chart and made every tile appear "stale" because the browser
	// kept painting OpenLayers' in-memory cache.
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, syscall.SIGINT, syscall.SIGTERM)
	logger.Info("running; ctrl+c to exit")
	<-sigs
	logger.Info("shutting down")
	return nil
}
