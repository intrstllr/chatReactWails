import { useCallback, useEffect, useRef, useState } from "react";
import type { ChangeEvent, FormEvent, MouseEvent as ReactMouseEvent, PointerEvent as ReactPointerEvent } from "react";
import type { MapCoordinateSystem, Point, PointRouting, Position, Route } from "../shared/api/gen/tracking/v1/tracking_pb";
import { PointType } from "../shared/api/gen/tracking/v1/tracking_pb";
import { trackingClient } from "../shared/api/client";
import "./App.css";

type Panel = "robot" | "point" | "route" | null;
type MapView = { x: number; y: number; width: number; height: number };
type DragState = { pointerId: number; clientX: number; clientY: number; view: MapView; scale: number };
type GridLine = { coordinate: number; position: number; label: string };

const initialMapView: MapView = { x: 0, y: 0, width: 1000, height: 600 };
const minZoom = 0.7;
const maxZoom = 100;

function gridStep(range: number): number {
  const roughStep = range / 10;
  const magnitude = 10 ** Math.floor(Math.log10(roughStep));
  const normalized = roughStep / magnitude;
  const factor = normalized <= 1 ? 1 : normalized <= 2 ? 2 : normalized <= 5 ? 5 : 10;
  return factor * magnitude;
}

function coordinateGrid(coordinates: MapCoordinateSystem | undefined, axis: "x" | "y", view: MapView): GridLine[] {
  if (!coordinates) {
    return Array.from({ length: axis === "x" ? 11 : 7 }, (_, index) => {
      const coordinate = axis === "x" ? index * 100 : index * 100;
      return {
        coordinate,
        position: coordinate,
        label: `${coordinate}`,
      };
    });
  }

  const min = axis === "x"
    ? Math.max(coordinates.sourceMinX, coordinates.sourceMinX + (view.x - coordinates.offsetX) / coordinates.scale)
    : Math.max(coordinates.sourceMinY, coordinates.sourceMaxY - (view.y + view.height - coordinates.offsetY) / coordinates.scale);
  const max = axis === "x"
    ? Math.min(coordinates.sourceMaxX, coordinates.sourceMinX + (view.x + view.width - coordinates.offsetX) / coordinates.scale)
    : Math.min(coordinates.sourceMaxY, coordinates.sourceMaxY - (view.y - coordinates.offsetY) / coordinates.scale);
  if (max <= min) return [];
  const step = gridStep(max - min);
  const first = Math.ceil(min / step - 1e-9) * step;
  const lines: GridLine[] = [];
  for (let value = first; value <= max + step * 1e-9 && lines.length < 100; value += step) {
    const position = axis === "x"
      ? coordinates.offsetX + (value - min) * coordinates.scale
      : coordinates.offsetY + (max - value) * coordinates.scale;
    const decimals = step < 1 ? Math.min(6, Math.ceil(-Math.log10(step)) + 1) : 0;
    lines.push({ coordinate: value, position, label: value.toFixed(decimals) });
  }
  return lines;
}

function clampMapOrigin(origin: number, viewSize: number, mapSize: number): number {
  return Math.max(Math.min(0, mapSize - viewSize), Math.min(Math.max(0, mapSize - viewSize), origin));
}

const pointTypes = [
  { value: PointType.WAYPOINT, label: "Промежуточная точка" },
  { value: PointType.START, label: "Старт" },
  { value: PointType.END, label: "Финиш" },
  { value: PointType.CHARGING, label: "Зарядная станция" },
  { value: PointType.LOADING, label: "Погрузка" },
];

function objectColor(id: string): string {
  let hash = 0;
  for (const character of id) hash = (hash * 31 + character.charCodeAt(0)) >>> 0;
  return `hsl(${hash % 360} 70% 72%)`;
}

export function App() {
  const [points, setPoints] = useState<Point[]>([]);
  const [routes, setRoutes] = useState<Route[]>([]);
  const [mapName, setMapName] = useState("");
  const [coordinateSystem, setCoordinateSystem] = useState<MapCoordinateSystem>();
  const [hoveredPoint, setHoveredPoint] = useState<Point>();
  const [positions, setPositions] = useState<Position[]>([]);
  const [routingRules, setRoutingRules] = useState<PointRouting[]>([]);
  const [connected, setConnected] = useState(false);
  const [panel, setPanel] = useState<Panel>(null);
  const [menuOpen, setMenuOpen] = useState(false);
  const [pointName, setPointName] = useState("");
  const [pointType, setPointType] = useState<PointType>(PointType.WAYPOINT);
  const [pointCoords, setPointCoords] = useState<{ x: number; y: number } | null>(null);
  const [robotName, setRobotName] = useState("");
  const [robotPointId, setRobotPointId] = useState("");
  const [fromPointId, setFromPointId] = useState("");
  const [toPointId, setToPointId] = useState("");
  const [routeRepeatable, setRouteRepeatable] = useState(false);
  const [selectedRobotId, setSelectedRobotId] = useState("");
  const [routingPointId, setRoutingPointId] = useState("");
  const [routingNextPointId, setRoutingNextPointId] = useState("");
  const [error, setError] = useState("");
  const [saving, setSaving] = useState(false);
  const [mapView, setMapView] = useState<MapView>(initialMapView);
  const [dragging, setDragging] = useState(false);
  const mapRef = useRef<SVGSVGElement>(null);
  const mapFileInputRef = useRef<HTMLInputElement>(null);
  const dragRef = useRef<DragState | null>(null);
  const mapViewRef = useRef(initialMapView);

  const updateMapView = useCallback((nextView: MapView) => {
    mapViewRef.current = nextView;
    setMapView(nextView);
  }, []);

  const screenToMap = useCallback((clientX: number, clientY: number) => {
    const svg = mapRef.current;
    const matrix = svg?.getScreenCTM();
    if (!svg || !matrix) return null;
    const point = svg.createSVGPoint();
    point.x = clientX;
    point.y = clientY;
    return point.matrixTransform(matrix.inverse());
  }, []);

  const zoomAt = useCallback((factor: number, clientX: number, clientY: number) => {
    const anchor = screenToMap(clientX, clientY);
    if (!anchor) return;
    const currentView = mapViewRef.current;
    const currentZoom = initialMapView.width / currentView.width;
    const nextZoom = Math.max(minZoom, Math.min(maxZoom, currentZoom * factor));
    const width = initialMapView.width / nextZoom;
    const height = initialMapView.height / nextZoom;
    const relativeX = (anchor.x - currentView.x) / currentView.width;
    const relativeY = (anchor.y - currentView.y) / currentView.height;
    updateMapView({
      x: clampMapOrigin(anchor.x - relativeX * width, width, 1000),
      y: clampMapOrigin(anchor.y - relativeY * height, height, 600),
      width,
      height,
    });
  }, [screenToMap, updateMapView]);

  useEffect(() => {
    const svg = mapRef.current;
    if (!svg) return;

    const handleWheel = (event: WheelEvent) => {
      event.preventDefault();
      zoomAt(event.deltaY < 0 ? 1.2 : 1 / 1.2, event.clientX, event.clientY);
    };

    svg.addEventListener("wheel", handleWheel, { passive: false });
    return () => svg.removeEventListener("wheel", handleWheel);
  }, [zoomAt]);

  useEffect(() => {
    const controller = new AbortController();
    let active = true;

    void trackingClient.getMap({}, { signal: controller.signal }).then((map) => {
      if (!active) return;
      setPoints(map.points);
      setRoutes(map.routes);
      setMapName(map.mapName);
      setCoordinateSystem(map.coordinateSystem);
      setRoutingRules(map.routingRules);
      setConnected(true);
    }).catch((reason: unknown) => {
      if (active) setError(reason instanceof Error ? reason.message : "Не удалось загрузить карту");
    });

    void (async () => {
      try {
        for await (const update of trackingClient.watchPositions({}, { signal: controller.signal })) {
          if (!active) return;
          if (!update.position) throw new Error("Поток вернул обновление без координат");
          const position = update.position;
          setConnected(true);
          setPositions((current) => {
            const next = new Map(current.map((position) => [position.shapeId, position]));
            next.set(position.shapeId, position);
            return Array.from(next.values());
          });
        }
      } catch (reason) {
        if (active) {
          setConnected(false);
          if (!controller.signal.aborted) setError(reason instanceof Error ? reason.message : "Поток координат прерван");
        }
      }
    })();

    return () => {
      active = false;
      controller.abort();
    };
  }, []);

  const robots = positions.filter((position) => position.isRobot);
  const firstRobotId = robots[0]?.shapeId;
  const effectiveRobotId = selectedRobotId || firstRobotId || "";

  const openPanel = (nextPanel: Exclude<Panel, null>) => {
    setError("");
    setPanel((current) => current === nextPanel ? null : nextPanel);
    if (nextPanel === "point") setPointCoords(null);
  };

  const handleMapClick = (event: ReactMouseEvent<SVGSVGElement>) => {
    if (panel !== "point") return;
    const point = screenToMap(event.clientX, event.clientY);
    if (!point) return;
    const x = point.x;
    const y = point.y;
    if (x < 0 || x > 1000 || y < 0 || y > 600) return;
    setPointCoords({ x: Math.round(x), y: Math.round(y) });
    setError("");
  };

  const handleMapPointerDown = (event: ReactPointerEvent<SVGSVGElement>) => {
    if (panel === "point" || event.button !== 0) return;
    const bounds = event.currentTarget.getBoundingClientRect();
    dragRef.current = {
      pointerId: event.pointerId,
      clientX: event.clientX,
      clientY: event.clientY,
      view: mapView,
      scale: Math.min(bounds.width / mapView.width, bounds.height / mapView.height),
    };
    event.currentTarget.setPointerCapture(event.pointerId);
    setDragging(true);
  };

  const handleMapPointerMove = (event: ReactPointerEvent<SVGSVGElement>) => {
    const drag = dragRef.current;
    if (!drag || drag.pointerId !== event.pointerId) return;
    const width = drag.view.width;
    const height = drag.view.height;
    const deltaX = (event.clientX - drag.clientX) / drag.scale;
    const deltaY = (event.clientY - drag.clientY) / drag.scale;
    updateMapView({
      ...drag.view,
      x: clampMapOrigin(drag.view.x - deltaX, width, 1000),
      y: clampMapOrigin(drag.view.y - deltaY, height, 600),
    });
  };

  const stopMapDrag = (event: ReactPointerEvent<SVGSVGElement>) => {
    if (dragRef.current?.pointerId !== event.pointerId) return;
    dragRef.current = null;
    setDragging(false);
  };

  const changeZoom = (factor: number) => {
    const bounds = mapRef.current?.getBoundingClientRect();
    if (!bounds) return;
    zoomAt(factor, bounds.left + bounds.width / 2, bounds.top + bounds.height / 2);
  };

  const handleAddPoint = async (event: FormEvent<HTMLFormElement>) => {
    event.preventDefault();
    if (!pointCoords) {
      setError("Сначала укажите место точки на карте");
      return;
    }
    setSaving(true);
    try {
      const response = await trackingClient.addPoint({
        label: pointName.trim(),
        x: pointCoords.x,
        y: pointCoords.y,
        type: pointType,
      });
      const point = response.point;
      if (!point) throw new Error("Сервер не вернул созданную точку");
      setPoints((current) => [...current, point]);
      setPointName("");
      setPointCoords(null);
      setPanel(null);
    } catch (reason) {
      setError(reason instanceof Error ? reason.message : "Не удалось добавить точку");
    } finally {
      setSaving(false);
    }
  };

  const handleAddRobot = async (event: FormEvent<HTMLFormElement>) => {
    event.preventDefault();
    setSaving(true);
    try {
      const response = await trackingClient.addRobot({ name: robotName.trim(), pointId: robotPointId });
      const position = response.position;
      if (!position) throw new Error("Сервер не вернул созданного робота");
      setPositions((current) => [...current.filter((item) => item.shapeId !== position.shapeId), position]);
      setSelectedRobotId(position.shapeId);
      setRobotName("");
      setPanel(null);
    } catch (reason) {
      setError(reason instanceof Error ? reason.message : "Не удалось добавить робота");
    } finally {
      setSaving(false);
    }
  };

  const handleSetPointRouting = async (event: FormEvent<HTMLFormElement>) => {
    event.preventDefault();
    setSaving(true);
    try {
      const response = await trackingClient.setPointRouting({
        robotId: effectiveRobotId,
        pointId: routingPointId,
        nextPointId: routingNextPointId || selectedPointRule?.nextPointId || "",
      });
      const rule = response.routingRule;
      if (!rule) throw new Error("Сервер не вернул правило маршрута");
      setRoutingRules((current) => [
        ...current.filter((item) => item.robotId !== rule.robotId || item.pointId !== rule.pointId),
        rule,
      ]);
    } catch (reason) {
      setError(reason instanceof Error ? reason.message : "Не удалось сохранить правило точки");
    } finally {
      setSaving(false);
    }
  };

  const handleSetRobotRunning = async (running: boolean) => {
    if (!effectiveRobotId) return;
    setSaving(true);
    try {
      const response = await trackingClient.setRobotRunning({ robotId: effectiveRobotId, running });
      const position = response.position;
      if (!position) throw new Error("Сервер не вернул состояние робота");
      setPositions((current) => current.map((item) => item.shapeId === position.shapeId ? position : item));
      setError("");
    } catch (reason) {
      setError(reason instanceof Error ? reason.message : "Не удалось изменить состояние маршрута");
    } finally {
      setSaving(false);
    }
  };

  const handleAddRoute = async (event: FormEvent<HTMLFormElement>) => {
    event.preventDefault();
    setSaving(true);
    try {
      const response = await trackingClient.addRoute({ fromPointId, toPointId, repeatable: routeRepeatable });
      const route = response.route;
      if (!route) throw new Error("Сервер не вернул созданную линию");
      setRoutes((current) => [...current, route]);
      setPanel(null);
    } catch (reason) {
      setError(reason instanceof Error ? reason.message : "Не удалось добавить линию");
    } finally {
      setSaving(false);
    }
  };

  const handleMapFileSelection = async (event: ChangeEvent<HTMLInputElement>) => {
    const file = event.target.files?.[0];
    event.target.value = "";
    if (!file) return;
    if (!window.confirm("Импорт заменит текущую карту и очистит роботов и их координаты. Продолжить?")) return;

    setSaving(true);
    setError("");
    try {
      const response = await trackingClient.importMap({ jsonContent: await file.text() });
      if (!response.map) throw new Error("Сервер не вернул импортированную карту");
      setPoints(response.map.points);
      setRoutes(response.map.routes);
      setRoutingRules(response.map.routingRules);
      setMapName(response.map.mapName);
      setCoordinateSystem(response.map.coordinateSystem);
      setPositions([]);
      setHoveredPoint(undefined);
      setSelectedRobotId("");
      updateMapView(initialMapView);
      setPanel(null);
    } catch (reason) {
      setError(reason instanceof Error ? reason.message : "Не удалось импортировать JSON-карту");
    } finally {
      setSaving(false);
    }
  };

  const pointById = new Map(points.map((point) => [point.id, point]));
  const selectedRobot = robots.find((robot) => robot.shapeId === effectiveRobotId);
  const selectedPointRule = routingRules.find((rule) => rule.robotId === effectiveRobotId && rule.pointId === routingPointId);
  const outgoingRoutes = routes.filter((route) => route.fromPointId === routingPointId);
  const xGrid = coordinateGrid(coordinateSystem, "x", mapView);
  const yGrid = coordinateGrid(coordinateSystem, "y", mapView);
  const zoom = initialMapView.width / mapView.width;
  const scaleDistance = coordinateSystem
    ? gridStep(((mapView.width * 0.15) / coordinateSystem.scale) * 10)
    : 0;
  const scaleBarWidth = scaleDistance * (coordinateSystem?.scale ?? 0);
  const plotLeft = coordinateSystem?.offsetX ?? 0;
  const plotRight = coordinateSystem
    ? plotLeft + (coordinateSystem.sourceMaxX - coordinateSystem.sourceMinX) * coordinateSystem.scale
    : 1000;
  const plotTop = coordinateSystem?.offsetY ?? 0;
  const plotBottom = coordinateSystem
    ? plotTop + (coordinateSystem.sourceMaxY - coordinateSystem.sourceMinY) * coordinateSystem.scale
    : 600;

  return (
    <main className={`map-app ${menuOpen ? "menu-open" : ""}`}>
      <svg
        ref={mapRef}
        className={`map-canvas ${panel === "point" ? "is-placing-point" : ""}`}
        style={{ cursor: panel === "point" ? "crosshair" : dragging ? "grabbing" : undefined }}
        viewBox={`${mapView.x} ${mapView.y} ${mapView.width} ${mapView.height}`}
        preserveAspectRatio="xMidYMid meet"
        role="img"
        aria-label="Карта точек и маршрутов"
        onPointerDown={handleMapPointerDown}
        onPointerMove={handleMapPointerMove}
        onPointerUp={stopMapDrag}
        onPointerCancel={stopMapDrag}
        onClick={handleMapClick}
      >
        <defs>
          <marker id="map-arrow" markerWidth="10" markerHeight="10" refX="8" refY="5" orient="auto">
            <path d="M0,0 L10,5 L0,10 z" fill="#a5b3bd" />
          </marker>
          <filter id="soft-shadow" x="-100%" y="-100%" width="300%" height="300%">
            <feGaussianBlur stdDeviation="5" />
          </filter>
        </defs>
        <g className="coordinate-grid">
          {xGrid.map((line) => (
            <g key={`x-${line.label}`}>
              <line x1={line.position} y1={plotTop} x2={line.position} y2={plotBottom} />
              <text className="coordinate-grid-x-label" x={line.position} y={plotBottom + 18}>{line.label}</text>
            </g>
          ))}
          {yGrid.map((line) => (
            <g key={`y-${line.label}`}>
              <line x1={plotLeft} y1={line.position} x2={plotRight} y2={line.position} />
              <text className="coordinate-grid-y-label" x={plotLeft - 8} y={line.position + 4}>{line.label}</text>
            </g>
          ))}
          <rect className="coordinate-grid-boundary" x={plotLeft} y={plotTop} width={plotRight - plotLeft} height={plotBottom - plotTop} />
        </g>
        {coordinateSystem && scaleBarWidth > 0 && (
          <g className="map-scale-bar" transform={`translate(${mapView.x + mapView.width * 0.035} ${mapView.y + mapView.height * 0.94})`}>
            <line x1="0" y1="0" x2={scaleBarWidth} y2="0" />
            <line x1="0" y1="-5" x2="0" y2="5" />
            <line x1={scaleBarWidth} y1="-5" x2={scaleBarWidth} y2="5" />
            <text x={scaleBarWidth / 2} y="-9">
              {scaleDistance.toLocaleString("ru-RU", { maximumSignificantDigits: 3 })} м
            </text>
          </g>
        )}
        {routes.map((route) => {
          const from = pointById.get(route.fromPointId);
          const to = pointById.get(route.toPointId);
          if (!from || !to) return null;
          return (
            <g key={route.id} className="map-route">
              <line x1={from.x} y1={from.y} x2={to.x} y2={to.y} markerEnd="url(#map-arrow)" />
            </g>
          );
        })}
        {points.map((point) => (
          <g
            key={point.id}
            className="map-point"
            transform={`translate(${point.x} ${point.y}) scale(${1 / zoom})`}
            onMouseEnter={() => setHoveredPoint(point)}
            onMouseLeave={() => setHoveredPoint(undefined)}
          >
            <title>{coordinateSystem ? `X: ${point.sourceX}, Y: ${point.sourceY}` : point.label}</title>
            <text className="map-point-mark" textAnchor="middle" dominantBaseline="central">-</text>
          </g>
        ))}
        {positions.map((position) => (
          <g
            key={position.shapeId}
            className={`map-robot ${position.running ? "is-running" : ""}`}
            transform={`translate(${position.x} ${position.y}) rotate(${position.headingDegrees})`}
            style={{ color: objectColor(position.shapeId) }}
          >
            <circle className="robot-halo" r="19" />
            <path d="M 0 -13 L 10 10 L 0 6 L -10 10 Z" />
            <text x="15" y="-14">{position.shapeId}</text>
          </g>
        ))}
        {panel === "point" && pointCoords && (
          <g className="new-point-preview" transform={`translate(${pointCoords.x} ${pointCoords.y})`}>
            <circle r="15" />
            <circle className="preview-core" r="5" />
          </g>
        )}
      </svg>

      <div className={`side-rail ${menuOpen ? "menu-open" : ""}`}>
        <button
          className="menu-toggle"
          aria-label={menuOpen ? "Свернуть меню" : "Открыть меню"}
          title={menuOpen ? "Свернуть меню" : "Открыть меню"}
          onClick={() => setMenuOpen((open) => !open)}
        >
          <span className="menu-toggle-icon">{menuOpen ? "×" : "☰"}</span>
        </button>
        <div className="rail-divider" />
        <button className={`tool-button ${panel === "robot" ? "selected" : ""}`} onClick={() => openPanel("robot")} aria-label="Добавить робота" title="Добавить робота">
          <span className="tool-icon robot-icon">◇</span>
          <span className="tool-label">Робот</span>
        </button>
        <button className={`tool-button ${panel === "point" ? "selected" : ""}`} onClick={() => openPanel("point")} aria-label="Добавить точку" title="Добавить точку">
          <span className="tool-icon point-icon">⊙</span>
          <span className="tool-label">Точка</span>
        </button>
        <button className={`tool-button ${panel === "route" ? "selected" : ""}`} onClick={() => openPanel("route")} aria-label="Добавить линию" title="Добавить линию">
          <span className="tool-icon route-icon">↗</span>
          <span className="tool-label">Линия</span>
        </button>
        <button className="tool-button" onClick={() => mapFileInputRef.current?.click()} aria-label="Загрузить карту из JSON" title="Загрузить карту из JSON" disabled={saving}>
          <span className="tool-icon route-icon">↑</span>
          <span className="tool-label">JSON-карта</span>
        </button>
        <input
          ref={mapFileInputRef}
          className="map-file-input"
          type="file"
          accept=".json,application/json"
          onChange={(event) => void handleMapFileSelection(event)}
          aria-label="Выберите JSON-файл карты"
        />
        <div className="rail-spacer" />
        <span className={`connection-indicator ${connected ? "online" : ""}`} title={connected ? "Связь активна" : "Нет связи с сервером"} />
      </div>

      {menuOpen && (
        <div className="menu-brand">
          <span className="brand-symbol">M</span>
          <span>Маршрут</span>
        </div>
      )}

      {panel && (
        <section className="tool-panel" aria-labelledby="panel-title">
          <header className="panel-header">
            <div>
              <span className="panel-kicker">КАРТА · НОВЫЙ ЭЛЕМЕНТ</span>
              <h1 id="panel-title">
                {panel === "robot" ? "Добавить робота" : panel === "point" ? "Добавить точку" : "Добавить линию"}
              </h1>
            </div>
            <button className="panel-close" onClick={() => setPanel(null)} aria-label="Закрыть">×</button>
          </header>

          {panel === "robot" && (
            <>
              <form className="tool-form" onSubmit={handleAddRobot}>
                <label>
                  Название робота
                  <input autoFocus value={robotName} onChange={(event) => setRobotName(event.target.value)} maxLength={48} placeholder="Например, Робот 01" required />
                </label>
                <label>
                  Начальная точка
                  <select value={robotPointId} onChange={(event) => setRobotPointId(event.target.value)} required>
                    <option value="">Выберите точку</option>
                    {points.map((point) => <option key={point.id} value={point.id}>{point.label}</option>)}
                  </select>
                </label>
                <button className="submit-button" type="submit" disabled={saving || points.length === 0}>
                  {saving ? "Добавление…" : "Добавить робота"}
                </button>
                {points.length === 0 && <p className="form-hint">Сначала добавьте точку на карту.</p>}
              </form>

              <div className="panel-separator" />
              <div className="panel-section-title">Управление маршрутом</div>
              <div className="tool-form">
                <label>
                  Робот
                  <select value={effectiveRobotId} onChange={(event) => {
                    setSelectedRobotId(event.target.value);
                    setRoutingNextPointId("");
                  }}>
                    <option value="">Выберите робота</option>
                    {robots.map((robot) => <option key={robot.shapeId} value={robot.shapeId}>{robot.shapeId}</option>)}
                  </select>
                </label>
                {selectedRobot && (
                  <p className="form-hint">
                    {selectedRobot.running
                      ? `Едет: ${selectedRobot.routeId || "выбирает следующий участок"}`
                      : `На точке: ${pointById.get(selectedRobot.pointId)?.label ?? "между точками"}`}
                  </p>
                )}
                <button
                  className={`submit-button ${selectedRobot?.running ? "stop-button" : ""}`}
                  type="button"
                  onClick={() => void handleSetRobotRunning(!selectedRobot?.running)}
                  disabled={saving || !selectedRobot}
                >
                  {saving ? "Подождите…" : selectedRobot?.running ? "Остановить маршрут" : "Запустить маршрут"}
                </button>
                {robots.length === 0 && <p className="form-hint">Добавьте робота, чтобы запустить его по настроенным точкам.</p>}
              </div>
            </>
          )}

          {panel === "point" && (
            <form className="tool-form" onSubmit={handleAddPoint}>
              <label>
                Название
                <input autoFocus value={pointName} onChange={(event) => setPointName(event.target.value)} maxLength={64} placeholder="Например, Склад" required />
              </label>
              <label>
                Тип точки
                <select value={pointType} onChange={(event) => setPointType(Number(event.target.value) as PointType)}>
                  {pointTypes.map((type) => <option key={type.value} value={type.value}>{type.label}</option>)}
                </select>
              </label>
              <button className={`coordinate-picker ${pointCoords ? "has-coordinate" : ""}`} type="button" onClick={() => setError("")}>
                <span className="coordinate-marker">⊙</span>
                <span>
                  <strong>{pointCoords ? "Место выбрано" : "Укажите место на карте"}</strong>
                  <small>{pointCoords ? `X ${pointCoords.x} · Y ${pointCoords.y}` : "Нажмите на нужное место за панелью"}</small>
                </span>
                <span className="coordinate-value">{pointCoords ? "✓" : "↗"}</span>
              </button>
              <button className="submit-button" type="submit" disabled={saving || !pointCoords}>
                {saving ? "Добавление…" : "Добавить точку"}
              </button>
            </form>
          )}

          {panel === "route" && (
            <>
              <form className="tool-form" onSubmit={handleAddRoute}>
                <label>
                  Начальная точка
                  <select value={fromPointId} onChange={(event) => setFromPointId(event.target.value)} required>
                    <option value="">Выберите точку</option>
                    {points.map((point) => <option key={point.id} value={point.id}>{point.label}</option>)}
                  </select>
                </label>
                <div className="route-connector"><span /> ↓ <span /></div>
                <label>
                  Конечная точка
                  <select value={toPointId} onChange={(event) => setToPointId(event.target.value)} required>
                    <option value="">Выберите точку</option>
                    {points.filter((point) => point.id !== fromPointId).map((point) => <option key={point.id} value={point.id}>{point.label}</option>)}
                  </select>
                </label>
                <label>
                  Режим маршрута
                  <select value={routeRepeatable ? "repeatable" : "one-time"} onChange={(event) => setRouteRepeatable(event.target.value === "repeatable")}>
                    <option value="repeatable">Многоразовый — робот продолжит движение</option>
                    <option value="one-time">Единоразовый — остановится в конечной точке</option>
                  </select>
                </label>
                <p className="form-hint">Робот точно доедет до координат конечной точки. Для многоразового маршрута дальнейший путь определяется правилом точки или единственной исходящей линией.</p>
                <button className="submit-button" type="submit" disabled={saving || points.length < 2 || !fromPointId || !toPointId || fromPointId === toPointId}>
                  {saving ? "Добавление…" : "Соединить точки"}
                </button>
                {points.length < 2 && <p className="form-hint">Для линии нужно минимум две точки.</p>}
              </form>

              <div className="panel-separator" />
              <div className="panel-section-title">Следующая точка для робота</div>
              <form className="tool-form" onSubmit={handleSetPointRouting}>
                <label>
                  Робот
                  <select value={effectiveRobotId} onChange={(event) => {
                    setSelectedRobotId(event.target.value);
                    setRoutingNextPointId("");
                  }} required>
                    <option value="">Выберите робота</option>
                    {robots.map((robot) => <option key={robot.shapeId} value={robot.shapeId}>{robot.shapeId}</option>)}
                  </select>
                </label>
                <label>
                  Если робот находится в точке
                  <select value={routingPointId} onChange={(event) => {
                    setRoutingPointId(event.target.value);
                    setRoutingNextPointId("");
                  }} required>
                    <option value="">Выберите точку</option>
                    {points.map((point) => <option key={point.id} value={point.id}>{point.label}</option>)}
                  </select>
                </label>
                <label>
                  Направить его к
                  <select
                    value={routingNextPointId || selectedPointRule?.nextPointId || ""}
                    onChange={(event) => setRoutingNextPointId(event.target.value)}
                    required
                  >
                    <option value="">Выберите исходящую точку</option>
                    {outgoingRoutes.map((route) => {
                      const point = pointById.get(route.toPointId);
                      return point ? <option key={route.id} value={point.id}>{point.label}</option> : null;
                    })}
                  </select>
                </label>
                <p className="form-hint">Если из точки выходит одна линия, робот выберет её сам. Если линий несколько, здесь задайте нужную для этого робота.</p>
                <button className="submit-button" type="submit" disabled={saving || !effectiveRobotId || !routingPointId || !(routingNextPointId || selectedPointRule?.nextPointId)}>
                  {saving ? "Сохранение…" : "Сохранить правило"}
                </button>
                {robots.length === 0 && <p className="form-hint">Сначала добавьте робота.</p>}
                {routingPointId && outgoingRoutes.length === 0 && <p className="form-hint">Из этой точки пока нет исходящих линий.</p>}
              </form>
            </>
          )}
          {error && <p className="form-error" role="alert">{error}</p>}
        </section>
      )}

      {mapName && <div className="map-caption"><strong>{mapName}</strong><span>{points.length} точек</span></div>}
      <div className="coordinate-readout" aria-live="polite">
        <strong>{hoveredPoint ? hoveredPoint.label : "Координаты курсора"}</strong>
        <span>
          {hoveredPoint && coordinateSystem
            ? `X ${hoveredPoint.sourceX.toFixed(3)} · Y ${hoveredPoint.sourceY.toFixed(3)}`
            : "Наведите на точку"}
        </span>
      </div>
      {!panel && error && <div className="map-error" role="alert">{error}</div>}
      <div className="map-controls" aria-label="Масштаб карты">
        <button aria-label="Приблизить карту" title="Приблизить" onClick={() => changeZoom(1.2)}>+</button>
        <span>{Math.round(initialMapView.width / mapView.width * 100)}%</span>
        <button aria-label="Отдалить карту" title="Отдалить" onClick={() => changeZoom(1 / 1.2)}>−</button>
        <button className="map-reset" aria-label="Сбросить масштаб" title="Сбросить масштаб" onClick={() => updateMapView(initialMapView)}>↺</button>
      </div>
    </main>
  );
}

export default App;
