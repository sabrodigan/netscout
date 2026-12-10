package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"time"

	"github.com/gorilla/mux"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
	"go.mongodb.org/mongo-driver/mongo/options"
)

func jsonResponse(w http.ResponseWriter, status int, data interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if data != nil {
		json.NewEncoder(w).Encode(data)
	}
}

func httpError(w http.ResponseWriter, status int, msg string) {
	jsonResponse(w, status, map[string]string{"error": msg})
}

// createScanHandler runs a new scan and stores it. Optional JSON body:
// {"cidr": "192.168.1.0/24", "ports": [22,80,443]}. Missing fields fall back
// to DEFAULT_CIDR (or the local /24 if unset) and the default port set.
func createScanHandler(w http.ResponseWriter, r *http.Request) {
	var req struct {
		CIDR  string `json:"cidr"`
		Ports []int  `json:"ports"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
		httpError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	if req.CIDR == "" {
		req.CIDR = os.Getenv("DEFAULT_CIDR")
	}
	if req.CIDR == "" {
		req.CIDR = localCIDR()
		if req.CIDR == "" {
			httpError(w, http.StatusBadRequest, "could not determine local network; supply a cidr")
			return
		}
	}

	log.Printf("Starting scan of %s", req.CIDR)
	scan, err := runScan(req.CIDR, req.Ports)
	if errors.Is(err, errScanInProgress) {
		httpError(w, http.StatusConflict, err.Error())
		return
	}
	if err != nil {
		httpError(w, http.StatusBadRequest, err.Error())
		return
	}
	scan.ID = primitive.NewObjectID()

	if _, err := scanCol.InsertOne(context.Background(), scan); err != nil {
		httpError(w, http.StatusInternalServerError, "failed to store scan")
		return
	}
	log.Printf("Scan of %s complete: %d hosts up", scan.CIDR, scan.HostCount)
	jsonResponse(w, http.StatusCreated, scan)
}

// defaultListLimit is the page size when a caller omits limit. Other apps
// already read this route and only use the first few summaries.
const defaultListLimit int64 = 10

// maxListLimit caps one page. The full history is walked with skip.
const maxListLimit int64 = 200

// listWindow reads limit and skip. limit defaults to defaultListLimit and
// must be at least 1. skip defaults to 0.
func listWindow(values url.Values) (skip, limit int64, err error) {
	limit = defaultListLimit
	if raw := values.Get("limit"); raw != "" {
		n, convErr := strconv.ParseInt(raw, 10, 64)
		if convErr != nil || n < 1 || n > maxListLimit {
			return 0, 0, fmt.Errorf("invalid limit")
		}
		limit = n
	}
	if raw := values.Get("skip"); raw != "" {
		n, convErr := strconv.ParseInt(raw, 10, 64)
		if convErr != nil || n < 0 {
			return 0, 0, fmt.Errorf("invalid skip")
		}
		skip = n
	}
	return skip, limit, nil
}

// listScansHandler returns one page of scan summaries, newest first.
// X-Total-Count is the number of scans stored, not the page size.
func listScansHandler(w http.ResponseWriter, r *http.Request) {
	writeScanPage(w, r, "failed to list scans")
}

// listArchivedScansHandler returns the same paged history as listScansHandler.
func listArchivedScansHandler(w http.ResponseWriter, r *http.Request) {
	writeScanPage(w, r, "failed to list archived scans")
}

func writeScanPage(w http.ResponseWriter, r *http.Request, failMsg string) {
	skip, limit, err := listWindow(r.URL.Query())
	if err != nil {
		httpError(w, http.StatusBadRequest, err.Error())
		return
	}
	total, err := scanCol.CountDocuments(context.Background(), bson.M{})
	if err != nil {
		httpError(w, http.StatusInternalServerError, failMsg)
		return
	}
	scans, err := listScanSummaries(skip, limit)
	if err != nil {
		httpError(w, http.StatusInternalServerError, failMsg)
		return
	}
	w.Header().Set("X-Total-Count", strconv.FormatInt(total, 10))
	jsonResponse(w, http.StatusOK, scans)
}

func listScanSummaries(skip, limit int64) ([]ScanSummary, error) {
	opts := options.Find().
		SetSort(bson.D{{Key: "finished_at", Value: -1}, {Key: "_id", Value: -1}}).
		SetProjection(bson.D{{Key: "hosts", Value: 0}, {Key: "ports", Value: 0}})
	if skip > 0 {
		opts.SetSkip(skip)
	}
	if limit > 0 {
		opts.SetLimit(limit)
	}
	cursor, err := scanCol.Find(context.Background(), bson.M{}, opts)
	if err != nil {
		return nil, err
	}
	var scans []ScanSummary
	if err := cursor.All(context.Background(), &scans); err != nil {
		return nil, err
	}
	if scans == nil {
		scans = []ScanSummary{}
	}
	return scans, nil
}

// getScanHandler returns a single full scan by id.
func getScanHandler(w http.ResponseWriter, r *http.Request) {
	id, err := primitive.ObjectIDFromHex(mux.Vars(r)["id"])
	if err != nil {
		httpError(w, http.StatusBadRequest, "invalid scan id")
		return
	}
	scan, err := findScanByID(id)
	if err != nil {
		httpError(w, http.StatusNotFound, "scan not found")
		return
	}
	jsonResponse(w, http.StatusOK, scan)
}

// latestScanHandler returns the most recent scan.
func latestScanHandler(w http.ResponseWriter, r *http.Request) {
	scan, err := findLatestScans(1)
	if err != nil || len(scan) == 0 {
		httpError(w, http.StatusNotFound, "no scans yet")
		return
	}
	jsonResponse(w, http.StatusOK, scan[0])
}

// compareScansHandler diffs two explicit scans: ?from={id}&to={id}.
func compareScansHandler(w http.ResponseWriter, r *http.Request) {
	fromID, err := primitive.ObjectIDFromHex(r.URL.Query().Get("from"))
	if err != nil {
		httpError(w, http.StatusBadRequest, "invalid 'from' id")
		return
	}
	toID, err := primitive.ObjectIDFromHex(r.URL.Query().Get("to"))
	if err != nil {
		httpError(w, http.StatusBadRequest, "invalid 'to' id")
		return
	}
	from, err := findScanByID(fromID)
	if err != nil {
		httpError(w, http.StatusNotFound, "'from' scan not found")
		return
	}
	to, err := findScanByID(toID)
	if err != nil {
		httpError(w, http.StatusNotFound, "'to' scan not found")
		return
	}
	jsonResponse(w, http.StatusOK, diffScans(from, to))
}

// latestDiffHandler diffs the two most recent scans (previous -> latest).
func latestDiffHandler(w http.ResponseWriter, r *http.Request) {
	scans, err := findLatestScans(2)
	if err != nil {
		httpError(w, http.StatusInternalServerError, "failed to load scans")
		return
	}
	if len(scans) < 2 {
		httpError(w, http.StatusConflict, "need at least two scans to compare")
		return
	}
	// findLatestScans returns newest first, so scans[1] is the previous scan.
	jsonResponse(w, http.StatusOK, diffScans(scans[1], scans[0]))
}

func findScanByID(id primitive.ObjectID) (*Scan, error) {
	var scan Scan
	err := scanCol.FindOne(context.Background(), bson.M{"_id": id}).Decode(&scan)
	if err != nil {
		return nil, err
	}
	return &scan, nil
}

func findLatestScans(n int64) ([]*Scan, error) {
	opts := options.Find().
		SetSort(bson.D{{Key: "finished_at", Value: -1}, {Key: "_id", Value: -1}}).
		SetLimit(n)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cursor, err := scanCol.Find(ctx, bson.M{}, opts)
	if err != nil {
		return nil, err
	}
	var scans []*Scan
	if err := cursor.All(ctx, &scans); err != nil {
		return nil, err
	}
	return scans, nil
}

// listPlacesHandler returns locations saved in pilocate, for the hosts in a scan.
func listPlacesHandler(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 4*time.Second)
	defer cancel()
	places, err := loadPlaces(ctx)
	if err != nil {
		httpError(w, http.StatusServiceUnavailable, "Pi locations are not available")
		return
	}
	jsonResponse(w, http.StatusOK, places)
}

// scanProgressHandler returns the progress of the currently active scan, if any.
func scanProgressHandler(w http.ResponseWriter, r *http.Request) {
	if !globalScanActive.Load() {
		jsonResponse(w, http.StatusOK, map[string]interface{}{"active": false})
		return
	}
	jsonResponse(w, http.StatusOK, map[string]interface{}{
		"active":  true,
		"scanned": globalScanScanned.Load(),
		"total":   globalScanTotal.Load(),
		"up":      globalScanUp.Load(),
	})
}
