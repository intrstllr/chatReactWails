package tracking

import (
	"context"
	"math"
	"testing"
	"time"

	"connectrpc.com/connect"
	trackingv1 "tracker/backend/gen/tracking/v1"
)

func TestNewServiceStartsWithAnEmptyMap(t *testing.T) {
	service := NewService()
	defer service.Close()

	mapResponse, err := service.GetMap(context.Background(), connect.NewRequest(&trackingv1.GetMapRequest{}))
	if err != nil {
		t.Fatalf("get map: %v", err)
	}
	if len(mapResponse.Msg.GetPoints()) != 0 || len(mapResponse.Msg.GetRoutes()) != 0 || mapResponse.Msg.GetMapName() != "" {
		t.Fatalf("expected empty initial map, got %+v", mapResponse.Msg)
	}
	snapshot, err := service.GetSnapshot(context.Background(), connect.NewRequest(&trackingv1.GetSnapshotRequest{}))
	if err != nil {
		t.Fatalf("get snapshot: %v", err)
	}
	if len(snapshot.Msg.GetPositions()) != 0 {
		t.Fatalf("expected no initial robots, got %+v", snapshot.Msg.GetPositions())
	}
}

func TestParseImportedMapNormalPositionsAsMapPoints(t *testing.T) {
	mapData, err := parseImportedMap(`{
		"header": {
			"mapName": "Тестовый склад",
			"minPos": {"x": -10, "y": -5},
			"maxPos": {"x": 10, "y": 5}
		},
		"normalPosList": [
			{"x": -10, "y": -5},
			{"x": 10, "y": 5}
		],
		"normalLineList": []
	}`)
	if err != nil {
		t.Fatalf("parse imported map: %v", err)
	}
	if mapData.GetMapName() != "Тестовый склад" || len(mapData.GetPoints()) != 2 || len(mapData.GetRoutes()) != 0 {
		t.Fatalf("unexpected imported map: %+v", mapData)
	}
	first, second := mapData.GetPoints()[0], mapData.GetPoints()[1]
	if first.GetType() != trackingv1.PointType_POINT_TYPE_WAYPOINT ||
		first.GetX() != 32 || first.GetY() != 534 ||
		second.GetX() != 968 || second.GetY() != 66 {
		t.Fatalf("normal positions were not mapped into map coordinates correctly: %+v", mapData.GetPoints())
	}
	if first.GetSourceX() != -10 || first.GetSourceY() != -5 ||
		second.GetSourceX() != 10 || second.GetSourceY() != 5 ||
		mapData.GetCoordinateSystem() == nil {
		t.Fatalf("original coordinates or grid metadata were not preserved: %+v", mapData)
	}
}

func TestImportMapReplacesSceneAndStopsExistingRobots(t *testing.T) {
	service := testServiceWithWarehouseShelf(t)
	defer service.Close()
	robot, err := service.AddRobot(context.Background(), connect.NewRequest(&trackingv1.AddRobotRequest{
		Name: "robot-before-import", PointId: "warehouse",
	}))
	if err != nil {
		t.Fatalf("add robot before import: %v", err)
	}
	if _, err := service.SetRobotRunning(context.Background(), connect.NewRequest(&trackingv1.SetRobotRunningRequest{
		RobotId: robot.Msg.GetPosition().GetShapeId(), Running: true,
	})); err != nil {
		t.Fatalf("start robot before import: %v", err)
	}

	response, err := service.ImportMap(context.Background(), connect.NewRequest(&trackingv1.ImportMapRequest{
		JsonContent: `{"header":{"mapName":"Загруженная карта","minPos":{"x":0,"y":0},"maxPos":{"x":1,"y":1}},"normalPosList":[{"x":0.5,"y":0.5}]}`,
	}))
	if err != nil {
		t.Fatalf("import map: %v", err)
	}
	if response.Msg.GetMap().GetMapName() != "Загруженная карта" || len(response.Msg.GetMap().GetPoints()) != 1 {
		t.Fatalf("unexpected import response: %+v", response.Msg.GetMap())
	}
	if response.Msg.GetMap().GetCoordinateSystem() == nil {
		t.Fatal("import response has no coordinate grid metadata")
	}
	snapshot, err := service.GetSnapshot(context.Background(), connect.NewRequest(&trackingv1.GetSnapshotRequest{}))
	if err != nil {
		t.Fatalf("get snapshot after import: %v", err)
	}
	if len(snapshot.Msg.GetPositions()) != 0 {
		t.Fatalf("positions from the replaced map were not cleared: %+v", snapshot.Msg.GetPositions())
	}
}

func TestParseImportedMapRejectsInvalidNormalPositions(t *testing.T) {
	for _, input := range []string{
		`not json`,
		`{"normalPosList":[]}`,
		`{"normalPosList":[{"x":NaN,"y":2}]}`,
	} {
		if _, err := parseImportedMap(input); err == nil {
			t.Errorf("parseImportedMap(%q) succeeded, want an error", input)
		}
	}
}

func TestPublishPositionValidatesAndStoresLatestPosition(t *testing.T) {
	service := testServiceWithWarehouseShelf(t)
	defer service.Close()
	invalid := connect.NewRequest(&trackingv1.PublishPositionRequest{ShapeId: "unit-1", RouteId: "missing"})
	if _, err := service.PublishPosition(context.Background(), invalid); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("expected invalid argument for unknown route, got %v", err)
	}

	req := connect.NewRequest(&trackingv1.PublishPositionRequest{
		ShapeId: "unit-1", RouteId: "route-warehouse-to-shelf", X: 410, Y: 195, HeadingDegrees: 30,
	})
	published, err := service.PublishPosition(context.Background(), req)
	if err != nil {
		t.Fatalf("publish position: %v", err)
	}
	if published.Msg.GetPosition().GetUpdatedAt() == nil {
		t.Fatal("published position has no server timestamp")
	}

	snapshot, err := service.GetSnapshot(context.Background(), connect.NewRequest(&trackingv1.GetSnapshotRequest{}))
	if err != nil {
		t.Fatalf("get snapshot: %v", err)
	}
	position := findPosition(t, snapshot.Msg.GetPositions(), "unit-1")
	if position.GetX() != 410 {
		t.Fatalf("unexpected snapshot: %+v", snapshot.Msg.GetPositions())
	}
}

func TestPublishPositionRejectsNonFiniteCoordinates(t *testing.T) {
	service := testServiceWithWarehouseShelf(t)
	defer service.Close()
	req := connect.NewRequest(&trackingv1.PublishPositionRequest{
		ShapeId: "unit-1", RouteId: "route-warehouse-to-shelf", X: math.NaN(),
	})
	if _, err := service.PublishPosition(context.Background(), req); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("expected invalid argument for non-finite coordinate, got %v", err)
	}
}

func TestAddPointRouteAndRobot(t *testing.T) {
	service := testServiceWithWarehouseShelf(t)
	defer service.Close()
	point, err := service.AddPoint(context.Background(), connect.NewRequest(&trackingv1.AddPointRequest{
		Label: "  Зарядка  ", X: 420, Y: 240, Type: trackingv1.PointType_POINT_TYPE_CHARGING,
	}))
	if err != nil {
		t.Fatalf("add point: %v", err)
	}
	if point.Msg.GetPoint().GetLabel() != "Зарядка" || point.Msg.GetPoint().GetType() != trackingv1.PointType_POINT_TYPE_CHARGING {
		t.Fatalf("unexpected point: %+v", point.Msg)
	}

	route, err := service.AddRoute(context.Background(), connect.NewRequest(&trackingv1.AddRouteRequest{
		FromPointId: "warehouse", ToPointId: point.Msg.GetPoint().GetId(), Repeatable: true,
	}))
	if err != nil {
		t.Fatalf("add route: %v", err)
	}
	if route.Msg.GetRoute().GetLabel() != "Склад — Зарядка" || !route.Msg.GetRoute().GetRepeatable() {
		t.Fatalf("unexpected route label: %q", route.Msg.GetRoute().GetLabel())
	}
	if _, err := service.AddRoute(context.Background(), connect.NewRequest(&trackingv1.AddRouteRequest{
		FromPointId: "warehouse", ToPointId: point.Msg.GetPoint().GetId(), Repeatable: true,
	})); connect.CodeOf(err) != connect.CodeAlreadyExists {
		t.Fatalf("expected duplicate route error, got %v", err)
	}

	robot, err := service.AddRobot(context.Background(), connect.NewRequest(&trackingv1.AddRobotRequest{
		Name: "Робот 01", PointId: point.Msg.GetPoint().GetId(),
	}))
	if err != nil {
		t.Fatalf("add robot: %v", err)
	}
	if robot.Msg.GetPosition().GetShapeId() != "Робот 01" || robot.Msg.GetPosition().GetPointId() != point.Msg.GetPoint().GetId() || robot.Msg.GetPosition().GetX() != 420 || robot.Msg.GetPosition().GetY() != 240 {
		t.Fatalf("unexpected robot position: %+v", robot.Msg)
	}
}

func TestAddPointAndRobotRejectInvalidInputs(t *testing.T) {
	service := testServiceWithWarehouseShelf(t)
	defer service.Close()
	if _, err := service.AddPoint(context.Background(), connect.NewRequest(&trackingv1.AddPointRequest{
		Label: "Invalid", X: 10, Y: 10, Type: trackingv1.PointType_POINT_TYPE_UNSPECIFIED,
	})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("expected invalid point type error, got %v", err)
	}

	if _, err := service.AddRobot(context.Background(), connect.NewRequest(&trackingv1.AddRobotRequest{
		Name: "Robot", PointId: "missing",
	})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("expected unknown robot point error, got %v", err)
	}
}

func TestRobotFollowsPointRoutingRulesAndStopsWithoutNextRule(t *testing.T) {
	service := testServiceWithWarehouseShelf(t)
	defer service.Close()

	point, err := service.AddPoint(context.Background(), connect.NewRequest(&trackingv1.AddPointRequest{
		Label: "Промежуточная", X: 510, Y: 90, Type: trackingv1.PointType_POINT_TYPE_WAYPOINT,
	}))
	if err != nil {
		t.Fatalf("add destination point: %v", err)
	}
	if _, err := service.AddRoute(context.Background(), connect.NewRequest(&trackingv1.AddRouteRequest{
		FromPointId: "warehouse", ToPointId: point.Msg.GetPoint().GetId(), Repeatable: true,
	})); err != nil {
		t.Fatalf("add first route: %v", err)
	}
	destination, err := service.AddPoint(context.Background(), connect.NewRequest(&trackingv1.AddPointRequest{
		Label: "Финиш", X: 520, Y: 90, Type: trackingv1.PointType_POINT_TYPE_END,
	}))
	if err != nil {
		t.Fatalf("add final point: %v", err)
	}
	if _, err := service.AddRoute(context.Background(), connect.NewRequest(&trackingv1.AddRouteRequest{
		FromPointId: point.Msg.GetPoint().GetId(), ToPointId: destination.Msg.GetPoint().GetId(), Repeatable: true,
	})); err != nil {
		t.Fatalf("add final route: %v", err)
	}
	robot, err := service.AddRobot(context.Background(), connect.NewRequest(&trackingv1.AddRobotRequest{
		Name: "robot-route-test", PointId: "warehouse",
	}))
	if err != nil {
		t.Fatalf("add robot: %v", err)
	}
	robotID := robot.Msg.GetPosition().GetShapeId()

	if _, err := service.SetRobotRunning(context.Background(), connect.NewRequest(&trackingv1.SetRobotRunningRequest{
		RobotId: robotID, Running: true,
	})); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("expected ambiguous outgoing routes to require a rule, got %v", err)
	}
	if _, err := service.SetPointRouting(context.Background(), connect.NewRequest(&trackingv1.SetPointRoutingRequest{
		RobotId: robotID, PointId: "warehouse", NextPointId: point.Msg.GetPoint().GetId(),
	})); err != nil {
		t.Fatalf("set point routing: %v", err)
	}
	if _, err := service.SetPointRouting(context.Background(), connect.NewRequest(&trackingv1.SetPointRoutingRequest{
		RobotId: robotID, PointId: point.Msg.GetPoint().GetId(), NextPointId: destination.Msg.GetPoint().GetId(),
	})); err != nil {
		t.Fatalf("set final point routing: %v", err)
	}
	if _, err := service.SetRobotRunning(context.Background(), connect.NewRequest(&trackingv1.SetRobotRunningRequest{
		RobotId: robotID, Running: true,
	})); err != nil {
		t.Fatalf("start robot: %v", err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		snapshot, err := service.GetSnapshot(context.Background(), connect.NewRequest(&trackingv1.GetSnapshotRequest{}))
		if err != nil {
			t.Fatalf("get snapshot: %v", err)
		}
		position := findPosition(t, snapshot.Msg.GetPositions(), robotID)
		if position.GetPointId() == destination.Msg.GetPoint().GetId() && !position.GetRunning() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("robot did not arrive at the destination and stop without another routing rule")
}

func TestOneTimeRouteStopsAtExactDestinationCoordinates(t *testing.T) {
	service := testServiceWithWarehouseShelf(t)
	defer service.Close()

	source, err := service.AddPoint(context.Background(), connect.NewRequest(&trackingv1.AddPointRequest{
		Label: "Источник", X: 110, Y: 125, Type: trackingv1.PointType_POINT_TYPE_START,
	}))
	if err != nil {
		t.Fatalf("add source point: %v", err)
	}
	destination, err := service.AddPoint(context.Background(), connect.NewRequest(&trackingv1.AddPointRequest{
		Label: "Цель", X: 137.25, Y: 159.75, Type: trackingv1.PointType_POINT_TYPE_END,
	}))
	if err != nil {
		t.Fatalf("add destination point: %v", err)
	}
	final, err := service.AddPoint(context.Background(), connect.NewRequest(&trackingv1.AddPointRequest{
		Label: "Дальше", X: 210, Y: 180, Type: trackingv1.PointType_POINT_TYPE_WAYPOINT,
	}))
	if err != nil {
		t.Fatalf("add following point: %v", err)
	}
	if _, err := service.AddRoute(context.Background(), connect.NewRequest(&trackingv1.AddRouteRequest{
		FromPointId: source.Msg.GetPoint().GetId(), ToPointId: destination.Msg.GetPoint().GetId(),
		Repeatable: false,
	})); err != nil {
		t.Fatalf("add one-time route: %v", err)
	}
	if _, err := service.AddRoute(context.Background(), connect.NewRequest(&trackingv1.AddRouteRequest{
		FromPointId: destination.Msg.GetPoint().GetId(), ToPointId: final.Msg.GetPoint().GetId(),
		Repeatable: true,
	})); err != nil {
		t.Fatalf("add following route: %v", err)
	}
	robot, err := service.AddRobot(context.Background(), connect.NewRequest(&trackingv1.AddRobotRequest{
		Name: "robot-one-time-test", PointId: source.Msg.GetPoint().GetId(),
	}))
	if err != nil {
		t.Fatalf("add robot: %v", err)
	}
	robotID := robot.Msg.GetPosition().GetShapeId()
	if _, err := service.SetRobotRunning(context.Background(), connect.NewRequest(&trackingv1.SetRobotRunningRequest{
		RobotId: robotID, Running: true,
	})); err != nil {
		t.Fatalf("start robot: %v", err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		snapshot, err := service.GetSnapshot(context.Background(), connect.NewRequest(&trackingv1.GetSnapshotRequest{}))
		if err != nil {
			t.Fatalf("get snapshot: %v", err)
		}
		position := findPosition(t, snapshot.Msg.GetPositions(), robotID)
		if position.GetPointId() == destination.Msg.GetPoint().GetId() && !position.GetRunning() {
			if position.GetX() != destination.Msg.GetPoint().GetX() || position.GetY() != destination.Msg.GetPoint().GetY() {
				t.Fatalf("robot stopped away from destination coordinates: got (%v, %v), want (%v, %v)",
					position.GetX(), position.GetY(), destination.Msg.GetPoint().GetX(), destination.Msg.GetPoint().GetY())
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("robot did not stop at the exact destination of its one-time route")
}

func TestRobotCanTravelDirectlyBetweenTwoPoints(t *testing.T) {
	service := testServiceWithWarehouseShelf(t)
	defer service.Close()

	start, err := service.AddPoint(context.Background(), connect.NewRequest(&trackingv1.AddPointRequest{
		Label: "Старт", X: 100, Y: 100, Type: trackingv1.PointType_POINT_TYPE_START,
	}))
	if err != nil {
		t.Fatalf("add start point: %v", err)
	}
	destination, err := service.AddPoint(context.Background(), connect.NewRequest(&trackingv1.AddPointRequest{
		Label: "Финиш", X: 110, Y: 100, Type: trackingv1.PointType_POINT_TYPE_END,
	}))
	if err != nil {
		t.Fatalf("add destination point: %v", err)
	}
	if _, err := service.AddRoute(context.Background(), connect.NewRequest(&trackingv1.AddRouteRequest{
		FromPointId: start.Msg.GetPoint().GetId(), ToPointId: destination.Msg.GetPoint().GetId(),
	})); err != nil {
		t.Fatalf("add direct route: %v", err)
	}
	robot, err := service.AddRobot(context.Background(), connect.NewRequest(&trackingv1.AddRobotRequest{
		Name: "robot-direct-test", PointId: start.Msg.GetPoint().GetId(),
	}))
	if err != nil {
		t.Fatalf("add robot: %v", err)
	}
	robotID := robot.Msg.GetPosition().GetShapeId()
	if _, err := service.SetRobotRunning(context.Background(), connect.NewRequest(&trackingv1.SetRobotRunningRequest{
		RobotId: robotID, Running: true,
	})); err != nil {
		t.Fatalf("start robot on direct route: %v", err)
	}

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		snapshot, err := service.GetSnapshot(context.Background(), connect.NewRequest(&trackingv1.GetSnapshotRequest{}))
		if err != nil {
			t.Fatalf("get snapshot: %v", err)
		}
		position := findPosition(t, snapshot.Msg.GetPositions(), robotID)
		if position.GetPointId() == destination.Msg.GetPoint().GetId() && !position.GetRunning() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("robot did not travel directly to the destination and stop")
}

func TestStopRobotPausesMovement(t *testing.T) {
	service := testServiceWithWarehouseShelf(t)
	defer service.Close()

	robot, err := service.AddRobot(context.Background(), connect.NewRequest(&trackingv1.AddRobotRequest{
		Name: "robot-stop-test", PointId: "warehouse",
	}))
	if err != nil {
		t.Fatalf("add robot: %v", err)
	}
	robotID := robot.Msg.GetPosition().GetShapeId()
	if _, err := service.SetPointRouting(context.Background(), connect.NewRequest(&trackingv1.SetPointRoutingRequest{
		RobotId: robotID, PointId: "warehouse", NextPointId: "shelf",
	})); err != nil {
		t.Fatalf("set point routing: %v", err)
	}
	if _, err := service.SetRobotRunning(context.Background(), connect.NewRequest(&trackingv1.SetRobotRunningRequest{
		RobotId: robotID, Running: true,
	})); err != nil {
		t.Fatalf("start robot: %v", err)
	}

	deadline := time.Now().Add(time.Second)
	var movingPosition *trackingv1.Position
	for time.Now().Before(deadline) {
		snapshot, err := service.GetSnapshot(context.Background(), connect.NewRequest(&trackingv1.GetSnapshotRequest{}))
		if err != nil {
			t.Fatalf("get snapshot: %v", err)
		}
		movingPosition = findPosition(t, snapshot.Msg.GetPositions(), robotID)
		if movingPosition.GetX() != 300 && movingPosition.GetRunning() {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if movingPosition == nil || movingPosition.GetX() == 300 {
		t.Fatal("robot did not start moving")
	}

	stopped, err := service.SetRobotRunning(context.Background(), connect.NewRequest(&trackingv1.SetRobotRunningRequest{
		RobotId: robotID, Running: false,
	}))
	if err != nil {
		t.Fatalf("stop robot: %v", err)
	}
	stoppedX := stopped.Msg.GetPosition().GetX()
	if stopped.Msg.GetPosition().GetRunning() {
		t.Fatal("robot still reports running after stop")
	}
	time.Sleep(100 * time.Millisecond)

	snapshot, err := service.GetSnapshot(context.Background(), connect.NewRequest(&trackingv1.GetSnapshotRequest{}))
	if err != nil {
		t.Fatalf("get snapshot after stop: %v", err)
	}
	if position := findPosition(t, snapshot.Msg.GetPositions(), robotID); position.GetRunning() || position.GetX() != stoppedX {
		t.Fatalf("robot continued moving after stop: %+v", position)
	}
}

func findPosition(t *testing.T, positions []*trackingv1.Position, robotID string) *trackingv1.Position {
	t.Helper()
	for _, position := range positions {
		if position.GetShapeId() == robotID {
			return position
		}
	}
	t.Fatalf("position for %q not found", robotID)
	return nil
}

func testServiceWithWarehouseShelf(t *testing.T) *Service {
	t.Helper()
	service := NewService()
	service.mapData = &trackingv1.GetMapResponse{
		MapName: "Тестовая карта",
		Points: []*trackingv1.Point{
			{Id: "warehouse", Label: "Склад", X: 300, Y: 300, Type: trackingv1.PointType_POINT_TYPE_LOADING},
			{Id: "shelf", Label: "Полка", X: 700, Y: 300, Type: trackingv1.PointType_POINT_TYPE_WAYPOINT},
		},
		Routes: []*trackingv1.Route{
			{Id: "route-warehouse-to-shelf", FromPointId: "warehouse", ToPointId: "shelf", Label: "Склад — Полка", Repeatable: true},
			{Id: "route-shelf-to-warehouse", FromPointId: "shelf", ToPointId: "warehouse", Label: "Полка — Склад", Repeatable: true},
		},
	}
	return service
}
