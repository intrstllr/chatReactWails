package tracking

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"sort"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
	trackingv1 "tracker/backend/gen/tracking/v1"
)

const maxMapJSONSize = 2 << 20
const maxImportedMapPoints = 5000

type importedMapJSON struct {
	Header struct {
		MapName string `json:"mapName"`
		MinPos  struct {
			X float64 `json:"x"`
			Y float64 `json:"y"`
		} `json:"minPos"`
		MaxPos struct {
			X float64 `json:"x"`
			Y float64 `json:"y"`
		} `json:"maxPos"`
	} `json:"header"`
	NormalPosList []struct {
		X float64 `json:"x"`
		Y float64 `json:"y"`
	} `json:"normalPosList"`
}

type Service struct {
	mu          sync.RWMutex
	positions   map[string]*trackingv1.Position
	robots      map[string]struct{}
	routing     map[string]map[string]string
	runs        map[string]*robotRun
	subscribers map[uint64]chan struct{}
	nextWatcher uint64
	mapData     *trackingv1.GetMapResponse
}

type robotRun struct {
	stop      chan struct{}
	fromPoint string
	toPoint   string
}

func (s *Service) routeBetweenLocked(fromPointID, toPointID string) (*trackingv1.Route, bool) {
	for _, route := range s.mapData.Routes {
		if route.GetFromPointId() == fromPointID && route.GetToPointId() == toPointID {
			return route, true
		}
	}
	return nil, false
}

func NewService() *Service {
	return &Service{
		positions:   make(map[string]*trackingv1.Position),
		robots:      make(map[string]struct{}),
		routing:     make(map[string]map[string]string),
		runs:        make(map[string]*robotRun),
		subscribers: make(map[uint64]chan struct{}),
		mapData:     &trackingv1.GetMapResponse{},
	}
}

func (s *Service) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for robotID, run := range s.runs {
		close(run.stop)
		delete(s.runs, robotID)
		if position := s.positions[robotID]; position != nil {
			position.Running = false
		}
	}
}

func (s *Service) GetMap(context.Context, *connect.Request[trackingv1.GetMapRequest]) (*connect.Response[trackingv1.GetMapResponse], error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	result := proto.Clone(s.mapData).(*trackingv1.GetMapResponse)
	for robotID, rules := range s.routing {
		for pointID, nextPointID := range rules {
			result.RoutingRules = append(result.RoutingRules, &trackingv1.PointRouting{
				RobotId: robotID, PointId: pointID, NextPointId: nextPointID,
			})
		}
	}
	sort.Slice(result.RoutingRules, func(i, j int) bool {
		if result.RoutingRules[i].GetRobotId() == result.RoutingRules[j].GetRobotId() {
			return result.RoutingRules[i].GetPointId() < result.RoutingRules[j].GetPointId()
		}
		return result.RoutingRules[i].GetRobotId() < result.RoutingRules[j].GetRobotId()
	})
	return connect.NewResponse(result), nil
}

func (s *Service) ImportMap(_ context.Context, req *connect.Request[trackingv1.ImportMapRequest]) (*connect.Response[trackingv1.ImportMapResponse], error) {
	mapData, err := parseImportedMap(req.Msg.GetJsonContent())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}

	s.mu.Lock()
	for _, run := range s.runs {
		close(run.stop)
	}
	s.runs = make(map[string]*robotRun)
	s.robots = make(map[string]struct{})
	s.positions = make(map[string]*trackingv1.Position)
	s.routing = make(map[string]map[string]string)
	s.mapData = mapData
	s.notifySubscribersLocked()
	result := proto.Clone(mapData).(*trackingv1.GetMapResponse)
	s.mu.Unlock()

	return connect.NewResponse(&trackingv1.ImportMapResponse{Map: result}), nil
}

func (s *Service) GetSnapshot(context.Context, *connect.Request[trackingv1.GetSnapshotRequest]) (*connect.Response[trackingv1.GetSnapshotResponse], error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return connect.NewResponse(&trackingv1.GetSnapshotResponse{Positions: s.snapshotLocked()}), nil
}

func (s *Service) PublishPosition(_ context.Context, req *connect.Request[trackingv1.PublishPositionRequest]) (*connect.Response[trackingv1.PublishPositionResponse], error) {
	input := req.Msg
	if input.GetShapeId() == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("shape_id is required"))
	}
	s.mu.RLock()
	_, routeExists := s.routeByIDLocked(input.GetRouteId())
	s.mu.RUnlock()
	if !routeExists {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("route_id does not exist"))
	}
	if !finiteInRange(input.GetX(), 0, 1000) || !finiteInRange(input.GetY(), 0, 600) {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("coordinates are outside the map"))
	}
	if !finiteInRange(input.GetHeadingDegrees(), 0, 360) || input.GetHeadingDegrees() == 360 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("heading_degrees must be in [0, 360)"))
	}

	position := &trackingv1.Position{
		ShapeId:        input.GetShapeId(),
		RouteId:        input.GetRouteId(),
		X:              input.GetX(),
		Y:              input.GetY(),
		HeadingDegrees: input.GetHeadingDegrees(),
		UpdatedAt:      timestamppb.Now(),
	}

	s.mu.Lock()
	if _, isRobot := s.robots[position.GetShapeId()]; isRobot {
		if s.runs[position.GetShapeId()] != nil {
			s.mu.Unlock()
			return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("остановите маршрут робота перед ручной отправкой координат"))
		}
	}
	s.positions[position.GetShapeId()] = position
	s.notifySubscribersLocked()
	s.mu.Unlock()

	return connect.NewResponse(&trackingv1.PublishPositionResponse{Position: position}), nil
}

func (s *Service) AddPoint(_ context.Context, req *connect.Request[trackingv1.AddPointRequest]) (*connect.Response[trackingv1.AddPointResponse], error) {
	input := req.Msg
	label := strings.TrimSpace(input.GetLabel())
	if label == "" || len([]rune(label)) > 64 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("название точки должно содержать от 1 до 64 символов"))
	}
	if !finiteInRange(input.GetX(), 0, 1000) || !finiteInRange(input.GetY(), 0, 600) {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("координаты точки за пределами карты"))
	}
	if !validPointType(input.GetType()) {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("неизвестный тип точки"))
	}
	id, err := newID("point")
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("создать ID точки: %w", err))
	}
	point := &trackingv1.Point{Id: id, Label: label, X: input.GetX(), Y: input.GetY(), Type: input.GetType()}

	s.mu.Lock()
	s.mapData.Points = append(s.mapData.Points, point)
	s.mu.Unlock()
	return connect.NewResponse(&trackingv1.AddPointResponse{Point: proto.Clone(point).(*trackingv1.Point)}), nil
}

func (s *Service) AddRoute(_ context.Context, req *connect.Request[trackingv1.AddRouteRequest]) (*connect.Response[trackingv1.AddRouteResponse], error) {
	input := req.Msg
	if input.GetFromPointId() == "" || input.GetToPointId() == "" || input.GetFromPointId() == input.GetToPointId() {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("выберите две разные точки маршрута"))
	}
	id, err := newID("route")
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("создать ID маршрута: %w", err))
	}

	s.mu.Lock()
	from, fromExists := s.pointByIDLocked(input.GetFromPointId())
	to, toExists := s.pointByIDLocked(input.GetToPointId())
	if !fromExists || !toExists {
		s.mu.Unlock()
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("одна из точек маршрута не найдена"))
	}
	for _, route := range s.mapData.Routes {
		if route.GetFromPointId() == input.GetFromPointId() && route.GetToPointId() == input.GetToPointId() {
			s.mu.Unlock()
			return nil, connect.NewError(connect.CodeAlreadyExists, errors.New("такой маршрут уже существует"))
		}
	}
	route := &trackingv1.Route{
		Id:          id,
		FromPointId: from.GetId(),
		ToPointId:   to.GetId(),
		Label:       from.GetLabel() + " — " + to.GetLabel(),
		Repeatable:  input.GetRepeatable(),
	}
	s.mapData.Routes = append(s.mapData.Routes, route)
	s.mu.Unlock()
	return connect.NewResponse(&trackingv1.AddRouteResponse{Route: proto.Clone(route).(*trackingv1.Route)}), nil
}

func (s *Service) AddRobot(_ context.Context, req *connect.Request[trackingv1.AddRobotRequest]) (*connect.Response[trackingv1.AddRobotResponse], error) {
	name := strings.TrimSpace(req.Msg.GetName())
	if name == "" || len([]rune(name)) > 48 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("название робота должно содержать от 1 до 48 символов"))
	}

	s.mu.Lock()
	point, exists := s.pointByIDLocked(req.Msg.GetPointId())
	if !exists {
		s.mu.Unlock()
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("выбранная точка не найдена"))
	}
	if _, exists := s.positions[name]; exists {
		s.mu.Unlock()
		return nil, connect.NewError(connect.CodeAlreadyExists, errors.New("робот с таким названием уже существует"))
	}

	position := &trackingv1.Position{
		ShapeId:   name,
		PointId:   point.GetId(),
		X:         point.GetX(),
		Y:         point.GetY(),
		UpdatedAt: timestamppb.Now(),
		IsRobot:   true,
	}
	s.positions[name] = position
	s.robots[name] = struct{}{}
	s.notifySubscribersLocked()
	s.mu.Unlock()
	return connect.NewResponse(&trackingv1.AddRobotResponse{Position: proto.Clone(position).(*trackingv1.Position)}), nil
}

func (s *Service) SetPointRouting(_ context.Context, req *connect.Request[trackingv1.SetPointRoutingRequest]) (*connect.Response[trackingv1.SetPointRoutingResponse], error) {
	input := req.Msg
	s.mu.Lock()
	defer s.mu.Unlock()

	if _, exists := s.robots[input.GetRobotId()]; !exists {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("робот не найден"))
	}
	if _, exists := s.pointByIDLocked(input.GetPointId()); !exists {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("точка не найдена"))
	}
	if _, exists := s.pointByIDLocked(input.GetNextPointId()); !exists {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("следующая точка не найдена"))
	}
	if _, exists := s.routeBetweenLocked(input.GetPointId(), input.GetNextPointId()); !exists {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("между выбранными точками нет исходящей линии"))
	}

	if s.routing[input.GetRobotId()] == nil {
		s.routing[input.GetRobotId()] = make(map[string]string)
	}
	s.routing[input.GetRobotId()][input.GetPointId()] = input.GetNextPointId()
	return connect.NewResponse(&trackingv1.SetPointRoutingResponse{RoutingRule: &trackingv1.PointRouting{
		RobotId:     input.GetRobotId(),
		PointId:     input.GetPointId(),
		NextPointId: input.GetNextPointId(),
	}}), nil
}

func (s *Service) SetRobotRunning(_ context.Context, req *connect.Request[trackingv1.SetRobotRunningRequest]) (*connect.Response[trackingv1.SetRobotRunningResponse], error) {
	robotID := req.Msg.GetRobotId()
	s.mu.Lock()
	defer s.mu.Unlock()

	if _, exists := s.robots[robotID]; !exists {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("робот не найден"))
	}
	position := s.positions[robotID]
	if !req.Msg.GetRunning() {
		if run := s.runs[robotID]; run != nil {
			close(run.stop)
			delete(s.runs, robotID)
		}
		position.Running = false
		position.UpdatedAt = timestamppb.Now()
		s.notifySubscribersLocked()
		return connect.NewResponse(&trackingv1.SetRobotRunningResponse{Position: proto.Clone(position).(*trackingv1.Position)}), nil
	}
	if s.runs[robotID] != nil {
		return connect.NewResponse(&trackingv1.SetRobotRunningResponse{Position: proto.Clone(position).(*trackingv1.Position)}), nil
	}

	run := &robotRun{stop: make(chan struct{})}
	if position.GetPointId() != "" {
		run.fromPoint = position.GetPointId()
	} else {
		route, exists := s.routeByIDLocked(position.GetRouteId())
		if !exists {
			return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("робот должен находиться на точке или направленной линии"))
		}
		run.fromPoint = route.GetFromPointId()
		run.toPoint = route.GetToPointId()
	}
	if run.toPoint == "" {
		nextPointID, hasSingleRoute := s.nextPointForRobotLocked(robotID, run.fromPoint)
		if nextPointID == "" {
			if hasSingleRoute {
				return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("для выбранного перехода не найдена линия"))
			}
			return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("из текущей точки нет единственной линии: добавьте линию или настройте правило робота"))
		}
		if _, exists := s.routeBetweenLocked(run.fromPoint, nextPointID); !exists {
			return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("исходящая линия для робота не найдена"))
		}
	}

	s.runs[robotID] = run
	position.Running = true
	position.IsRobot = true
	position.UpdatedAt = timestamppb.Now()
	s.notifySubscribersLocked()
	go s.runRobot(robotID, run)
	return connect.NewResponse(&trackingv1.SetRobotRunningResponse{Position: proto.Clone(position).(*trackingv1.Position)}), nil
}

func (s *Service) runRobot(robotID string, run *robotRun) {
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	lastUpdate := time.Now()

	for {
		select {
		case <-run.stop:
			return
		case now := <-ticker.C:
			s.mu.Lock()
			if s.runs[robotID] != run {
				s.mu.Unlock()
				return
			}

			position := s.positions[robotID]
			if run.toPoint == "" {
				run.fromPoint = position.GetPointId()
				run.toPoint, _ = s.nextPointForRobotLocked(robotID, run.fromPoint)
				route, routeExists := s.routeBetweenLocked(run.fromPoint, run.toPoint)
				_, fromExists := s.pointByIDLocked(run.fromPoint)
				_, toExists := s.pointByIDLocked(run.toPoint)
				if !routeExists || !fromExists || !toExists {
					s.stopRobotLocked(robotID, position)
					s.mu.Unlock()
					return
				}
				position.RouteId = route.GetId()
				position.PointId = ""
			}

			_, fromExists := s.pointByIDLocked(run.fromPoint)
			to, toExists := s.pointByIDLocked(run.toPoint)
			if !fromExists || !toExists {
				s.stopRobotLocked(robotID, position)
				s.mu.Unlock()
				return
			}

			deltaTime := now.Sub(lastUpdate).Seconds()
			lastUpdate = now
			deltaX := to.GetX() - position.GetX()
			deltaY := to.GetY() - position.GetY()
			distance := math.Hypot(deltaX, deltaY)
			step := 180 * deltaTime
			if distance <= step || distance == 0 {
				position.X = to.GetX()
				position.Y = to.GetY()
				position.PointId = to.GetId()
				position.RouteId = ""
				position.UpdatedAt = timestamppb.Now()
				route, routeExists := s.routeBetweenLocked(run.fromPoint, run.toPoint)
				run.fromPoint = to.GetId()
				run.toPoint = ""
				if !routeExists || !route.GetRepeatable() {
					s.stopRobotLocked(robotID, position)
					s.mu.Unlock()
					return
				}
			} else {
				position.X += deltaX / distance * step
				position.Y += deltaY / distance * step
				position.HeadingDegrees = (math.Atan2(deltaY, deltaX)*180/math.Pi + 90 + 360)
				position.HeadingDegrees = math.Mod(position.HeadingDegrees, 360)
				position.UpdatedAt = timestamppb.Now()
			}
			s.notifySubscribersLocked()
			s.mu.Unlock()
		}
	}
}

func (s *Service) nextPointForRobotLocked(robotID, pointID string) (string, bool) {
	if nextPointID := s.routing[robotID][pointID]; nextPointID != "" {
		return nextPointID, true
	}

	nextPointID := ""
	for _, route := range s.mapData.Routes {
		if route.GetFromPointId() != pointID {
			continue
		}
		if nextPointID != "" {
			return "", false
		}
		nextPointID = route.GetToPointId()
	}
	return nextPointID, nextPointID != ""
}

func (s *Service) stopRobotLocked(robotID string, position *trackingv1.Position) {
	position.Running = false
	position.UpdatedAt = timestamppb.Now()
	delete(s.runs, robotID)
	s.notifySubscribersLocked()
}

func (s *Service) WatchPositions(ctx context.Context, _ *connect.Request[trackingv1.WatchPositionsRequest], stream *connect.ServerStream[trackingv1.WatchPositionsResponse]) error {
	s.mu.Lock()
	s.nextWatcher++
	watcherID := s.nextWatcher
	updates := make(chan struct{}, 1)
	s.subscribers[watcherID] = updates
	initial := s.snapshotLocked()
	s.mu.Unlock()

	defer func() {
		s.mu.Lock()
		delete(s.subscribers, watcherID)
		s.mu.Unlock()
	}()

	for _, position := range initial {
		if err := stream.Send(&trackingv1.WatchPositionsResponse{Position: position}); err != nil {
			return err
		}
	}

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-updates:
			s.mu.RLock()
			positions := s.snapshotLocked()
			s.mu.RUnlock()
			for _, position := range positions {
				if err := stream.Send(&trackingv1.WatchPositionsResponse{Position: position}); err != nil {
					return err
				}
			}
		}
	}
}

func (s *Service) snapshotLocked() []*trackingv1.Position {
	ids := make([]string, 0, len(s.positions))
	for id := range s.positions {
		ids = append(ids, id)
	}
	sort.Strings(ids)

	positions := make([]*trackingv1.Position, 0, len(ids))
	for _, id := range ids {
		position := s.positions[id]
		positions = append(positions, &trackingv1.Position{
			ShapeId:        position.GetShapeId(),
			RouteId:        position.GetRouteId(),
			X:              position.GetX(),
			Y:              position.GetY(),
			HeadingDegrees: position.GetHeadingDegrees(),
			UpdatedAt:      position.GetUpdatedAt(),
			PointId:        position.GetPointId(),
			Running:        position.GetRunning(),
			IsRobot:        position.GetIsRobot(),
		})
	}

	return positions
}

func (s *Service) pointByIDLocked(id string) (*trackingv1.Point, bool) {
	for _, point := range s.mapData.Points {
		if point.GetId() == id {
			return point, true
		}
	}
	return nil, false
}

func (s *Service) routeByIDLocked(id string) (*trackingv1.Route, bool) {
	for _, route := range s.mapData.Routes {
		if route.GetId() == id {
			return route, true
		}
	}
	return nil, false
}

func (s *Service) notifySubscribersLocked() {
	for _, subscriber := range s.subscribers {
		select {
		case subscriber <- struct{}{}:
		default:
		}
	}
}

func validPointType(pointType trackingv1.PointType) bool {
	return pointType >= trackingv1.PointType_POINT_TYPE_WAYPOINT && pointType <= trackingv1.PointType_POINT_TYPE_LOADING
}

func newID(prefix string) (string, error) {
	var random [8]byte
	if _, err := rand.Read(random[:]); err != nil {
		return "", err
	}
	return fmt.Sprintf("%s-%x", prefix, random), nil
}

func finiteInRange(value, min, max float64) bool {
	return !math.IsNaN(value) && !math.IsInf(value, 0) && value >= min && value <= max
}

func parseImportedMap(content string) (*trackingv1.GetMapResponse, error) {
	log.Printf("map import: parsing JSON content (%d bytes)", len(content))
	if len(content) == 0 {
		return nil, errors.New("файл карты пуст")
	}
	if len(content) > maxMapJSONSize {
		return nil, errors.New("размер JSON карты превышает 2 МБ")
	}

	var input importedMapJSON
	if err := json.Unmarshal([]byte(content), &input); err != nil {
		return nil, fmt.Errorf("не удалось прочитать JSON карты: %w", err)
	}
	log.Printf("map import: JSON parsed, map=%q normalPosList=%d", input.Header.MapName, len(input.NormalPosList))
	if len(input.NormalPosList) == 0 {
		return nil, errors.New("в JSON не найден непустой normalPosList")
	}
	if len(input.NormalPosList) > maxImportedMapPoints {
		return nil, fmt.Errorf("в карте слишком много normalPosList: максимум %d точек", maxImportedMapPoints)
	}
	for index, point := range input.NormalPosList {
		log.Printf("map import: read normalPosList[%d/%d] source=(%.6f, %.6f)", index+1, len(input.NormalPosList), point.X, point.Y)
		if !finiteInRange(point.X, -1e9, 1e9) || !finiteInRange(point.Y, -1e9, 1e9) {
			return nil, fmt.Errorf("normalPosList[%d] содержит некорректные координаты", index)
		}
	}

	minX, maxX := input.Header.MinPos.X, input.Header.MaxPos.X
	minY, maxY := input.Header.MinPos.Y, input.Header.MaxPos.Y
	validBounds := finiteInRange(minX, -1e9, 1e9) && finiteInRange(maxX, -1e9, 1e9) &&
		finiteInRange(minY, -1e9, 1e9) && finiteInRange(maxY, -1e9, 1e9) &&
		minX < maxX && minY < maxY
	if !validBounds {
		minX, maxX = input.NormalPosList[0].X, input.NormalPosList[0].X
		minY, maxY = input.NormalPosList[0].Y, input.NormalPosList[0].Y
	}
	for _, point := range input.NormalPosList {
		if point.X < minX {
			minX = point.X
		}
		if point.X > maxX {
			maxX = point.X
		}
		if point.Y < minY {
			minY = point.Y
		}
		if point.Y > maxY {
			maxY = point.Y
		}
	}
	if minX == maxX {
		minX -= 0.5
		maxX += 0.5
	}
	if minY == maxY {
		minY -= 0.5
		maxY += 0.5
	}

	const canvasWidth, canvasHeight, padding = 1000.0, 600.0, 32.0
	scale := math.Min((canvasWidth-2*padding)/(maxX-minX), (canvasHeight-2*padding)/(maxY-minY))
	offsetX := (canvasWidth - (maxX-minX)*scale) / 2
	offsetY := (canvasHeight - (maxY-minY)*scale) / 2
	points := make([]*trackingv1.Point, 0, len(input.NormalPosList))
	for index, point := range input.NormalPosList {
		x := offsetX + (point.X-minX)*scale
		y := offsetY + (maxY-point.Y)*scale
		generated := &trackingv1.Point{
			Id:      fmt.Sprintf("normal-position-%04d", index+1),
			Label:   fmt.Sprintf("Точка %d", index+1),
			X:       x,
			Y:       y,
			Type:    trackingv1.PointType_POINT_TYPE_WAYPOINT,
			SourceX: point.X,
			SourceY: point.Y,
		}
		points = append(points, generated)
		log.Printf("map import: generated point[%d/%d] id=%q map=(%.2f, %.2f)",
			index+1, len(input.NormalPosList), generated.GetId(), generated.GetX(), generated.GetY())
	}

	mapName := strings.TrimSpace(input.Header.MapName)
	if mapName == "" {
		mapName = "Импортированная карта"
	}
	log.Printf("map import: completed map=%q generated_points=%d", mapName, len(points))
	return &trackingv1.GetMapResponse{
		MapName: mapName,
		Points:  points,
		CoordinateSystem: &trackingv1.MapCoordinateSystem{
			SourceMinX: minX,
			SourceMaxX: maxX,
			SourceMinY: minY,
			SourceMaxY: maxY,
			Scale:      scale,
			OffsetX:    offsetX,
			OffsetY:    offsetY,
		},
	}, nil
}
