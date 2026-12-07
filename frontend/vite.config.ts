import { defineConfig } from "vite";
import react from "@vitejs/plugin-react";

export default defineConfig({
  plugins: [react()],
  server: {
    proxy: {
      "/tracking.v1.TrackingService/": process.env.TRACKING_API_URL ?? "http://localhost:8081",
    },
  },
});
