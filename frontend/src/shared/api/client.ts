import { createPromiseClient } from "@connectrpc/connect";
import { createConnectTransport } from "@connectrpc/connect-web";
import { TrackingService } from "./gen/tracking/v1/tracking_connect";

const transport = createConnectTransport({
  baseUrl: window.location.origin,
});

export const trackingClient = createPromiseClient(TrackingService, transport);
