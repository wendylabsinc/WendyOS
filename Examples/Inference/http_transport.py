"""Authenticated diagnostic requests never follow HTTP redirects."""
import urllib.error
import urllib.request


class RejectRedirects(urllib.request.HTTPRedirectHandler):
    def http_error_302(self, request, response, code, message, headers):
        response.close()
        raise urllib.error.HTTPError(request.full_url, code,
            "Redirects are forbidden for authenticated inference requests", headers, None)

    http_error_301 = http_error_303 = http_error_307 = http_error_308 = http_error_302


_OPENER = urllib.request.build_opener(RejectRedirects())


def open_request(request, *, timeout):
    return _OPENER.open(request, timeout=timeout)
