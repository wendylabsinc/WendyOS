#!/usr/bin/env python3
"""
Simple Hello World Python HTTP Server
"""


from http.server import ThreadingHTTPServer, BaseHTTPRequestHandler
import json
import os


class HelloWorldHandler(BaseHTTPRequestHandler):
    protocol_version = 'HTTP/1.1'
    # Bound idle keep-alive connections and incomplete request headers/bodies.
    timeout = 15

    def handle_one_request(self):
        # A browser can leave a connection idle before or between requests.
        # Once the first byte arrives, keep the normal request timeout logging.
        try:
            self.rfile.peek(1)
        except TimeoutError:
            self.close_connection = True
            return
        super().handle_one_request()

    def send_body(self, status, content_type, body):
        payload = body.encode('utf-8')
        self.send_response(status)
        self.send_header('Content-type', content_type)
        self.send_header('Content-Length', str(len(payload)))
        self.end_headers()
        self.wfile.write(payload)

    def do_GET(self):
        if self.path == '/':
            html_content = """
            <!doctype html>
            <html lang="en">
            <head>
                <meta charset="utf-8">
                <meta name="viewport" content="width=device-width,initial-scale=1,viewport-fit=cover">
                <meta name="color-scheme" content="light dark">
                <meta name="theme-color" content="#f1eee7" media="(prefers-color-scheme: light)">
                <meta name="theme-color" content="#242b35" media="(prefers-color-scheme: dark)">
                <link rel="icon" href="data:,">
                <title>Hello Python · Wendy</title>
                <style>
                    :root {
                        --page:#f1eee7; --ink:#171c23; --muted:#5b5a56;
                        --border:#d7d5cf; --seafoam:#9fe2bf; --green:#2a7050;
                        font-family:"Geist",ui-sans-serif,system-ui,-apple-system,sans-serif;
                        background:var(--page); color:var(--ink);
                    }
                    @media (prefers-color-scheme:dark) {
                        :root {
                            --page:#242b35; --ink:#f1eee7; --muted:#c0beb8;
                            --border:#505862; --green:#9fe2bf;
                        }
                    }
                    * { box-sizing:border-box; }
                    body { margin:0; min-height:100vh; }
                    main { margin:auto; max-width:1040px; padding:clamp(28px,min(6vw,7vh),80px); }
                    .brand { align-items:center; border-bottom:1px solid var(--border); display:flex; gap:18px; padding-bottom:28px; }
                    .mark { height:34px; position:relative; transform:scale(.8) rotate(45deg); width:34px; }
                    .mark::before { border:6px solid var(--ink); content:""; inset:0; position:absolute; }
                    .mark::after { background:var(--ink); content:""; height:22px; left:18px; position:absolute; top:-6px; width:22px; }
                    .brand strong { font-size:18px; letter-spacing:.08em; }
                    .eyebrow { color:var(--green); font:600 12px/1.2 ui-monospace,SFMono-Regular,monospace; letter-spacing:.16em; text-transform:uppercase; }
                    h1 { font-size:clamp(52px,min(9vw,12vh),104px); font-weight:500; letter-spacing:-.04em; line-height:.96; margin:min(9vh,72px) 0 20px; }
                    .lede { color:var(--muted); font-size:clamp(18px,2vw,24px); line-height:1.45; max-width:680px; }
                    .status { align-items:center; border-bottom:1px solid var(--border); border-top:1px solid var(--border); display:grid; gap:20px; grid-template-columns:1fr auto; margin-top:min(8vh,64px); padding:24px 0; }
                    .status strong { color:var(--green); font-size:18px; }
                    .status strong::before { background:var(--green); border-radius:50%; content:""; display:inline-block; height:9px; margin-right:10px; width:9px; }
                    .links { display:flex; flex-wrap:wrap; gap:10px; }
                    a { background:var(--seafoam); color:#171c23; font-weight:650; min-height:48px; padding:13px 17px; text-decoration:none; }
                    a.secondary, a.home { background:transparent; border:1px solid var(--border); color:var(--ink); }
                    a.home { margin-left:auto; }
                    a:focus-visible { outline:2px solid var(--green); outline-offset:3px; }
                    a:hover { text-decoration:underline; text-underline-offset:3px; }
                    a:active { opacity:.75; }
                    @media(max-width:640px) {
                        main { padding:24px; }
                        h1 { margin-top:54px; }
                        .status { align-items:start; grid-template-columns:1fr; }
                    }
                    @media(max-height:560px) {
                        main { padding:16px 20px; }
                        .brand { gap:12px; padding-bottom:12px; }
                        .brand strong { font-size:14px; }
                        .mark { transform:scale(.62) rotate(45deg); }
                        .eyebrow { margin:16px 0 0; font-size:10px; }
                        h1 { font-size:clamp(34px,9vw,54px); margin:10px 0; }
                        h1 br { display:none; }
                        .lede { font-size:14px; margin:0; }
                        .status { gap:12px; margin-top:16px; padding:14px 0; }
                        .status strong, a { font-size:14px; }
                        a { padding:11px 12px; min-height:42px; }
                    }
                </style>
            </head>
            <body>
                <main>
                    <header class="brand"><span class="mark" aria-hidden="true"></span><strong>WENDY</strong><a class="home" href="http://127.0.0.1:8088/">← Home</a></header>
                    <p class="eyebrow">WendyOS example · Python</p>
                    <h1>Hello,<br> edge.</h1>
                    <p class="lede">A small Python HTTP service running locally on a WendyOS device.</p>
                    <section class="status" aria-label="Service status">
                        <strong>Service online</strong>
                        <nav class="links"><a href="/api/hello">Open JSON API ↗</a><a class="secondary" href="/health">Health check</a></nav>
                    </section>
                </main>
                <script>
                    // The launcher runs on the device. Loopback in Bridge points at the viewer's computer.
                    if (window.self !== window.top) document.querySelector(".home").remove();
                </script>
            </body>
            </html>
            """
            self.send_body(200, 'text/html', html_content)
            
        elif self.path == '/api/hello':
            response = {
                "message": "Hello World!",
                "status": "success",
                "server": "Python HTTP Server"
            }
            self.send_body(200, 'application/json', json.dumps(response, indent=2))
            
        elif self.path == '/health':
            health_response = {
                "status": "healthy",
                "message": "Server is running"
            }
            self.send_body(200, 'application/json', json.dumps(health_response))
            
        else:
            error_response = {
                "error": "Not Found",
                "message": f"Path {self.path} not found"
            }
            self.send_body(404, 'application/json', json.dumps(error_response))

    def do_POST(self):
        if self.path == '/api/echo':
            content_length = int(self.headers['Content-Length'])
            post_data = self.rfile.read(content_length)
            
            response = {
                "message": "Echo endpoint",
                "received_data": post_data.decode('utf-8'),
                "status": "success"
            }
            self.send_body(200, 'application/json', json.dumps(response, indent=2))
        else:
            error_response = {
                "error": "Not Found",
                "message": f"POST endpoint {self.path} not found"
            }
            self.send_body(404, 'application/json', json.dumps(error_response))

    def log_message(self, format, *args):
        print(f"[{self.date_time_string()}] {format % args}", flush=True)

def run_server(port=8000):
    server_address = ('0.0.0.0', port)
    httpd = ThreadingHTTPServer(server_address, HelloWorldHandler)
    print(f"Starting server on {server_address[0]}:{server_address[1]}", flush=True)
    print(f"Visit http://localhost:{port} to see the Hello World page", flush=True)
    print(f"API endpoints available:", flush=True)
    print(f"  GET  /api/hello - JSON hello message", flush=True)
    print(f"  GET  /health - Health check", flush=True)
    print(f"  POST /api/echo - Echo back posted data", flush=True)
    print("Server is ready to accept connections...", flush=True)
    
    try:
        httpd.serve_forever()
    except KeyboardInterrupt:
        print("\nShutting down server...", flush=True)
        httpd.shutdown()

if __name__ == '__main__':
    port = int(os.environ.get('PORT', 8000))
    run_server(port)
