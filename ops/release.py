#!/usr/bin/env python3
"""Check a Solitudes installation or upgrade its single Compose service."""
import argparse
import fcntl
from http.client import HTTPException
import json
from pathlib import Path
import re
import subprocess
import sys
from urllib.parse import urlsplit
from urllib.request import HTTPRedirectHandler, build_opener, Request
from xml.etree import ElementTree


FAILURES = (OSError, ValueError, ElementTree.ParseError, HTTPException, subprocess.CalledProcessError)


class NoRedirect(HTTPRedirectHandler):
    def redirect_request(self, *args, **kwargs):
        return None


def origin(raw):
    url = urlsplit(raw)
    loopback = url.hostname in ('127.0.0.1', '::1', 'localhost')
    if (not url.hostname or url.username is not None or url.path not in ('', '/')
            or url.query or url.fragment
            or not (url.scheme == 'https' or loopback and url.scheme == 'http')):
        raise ValueError('use the canonical HTTPS origin or a loopback HTTP server')
    return raw.rstrip('/')


def read_page(url):
    request = Request(url, headers={'User-Agent': 'Solitudes-Release-Check',
                                    'Cache-Control': 'no-cache'})
    with build_opener(NoRedirect).open(request, timeout=8) as response:
        limit = 16 << 20
        data = response.read(limit + 1)
        if response.status != 200 or len(data) > limit:
            raise ValueError('unexpected response for ' + urlsplit(url).path)
        return data


def check(base, federation):
    base = origin(base)
    for path in ('/-/live', '/-/ready'):
        if read_page(base + path).strip() != b'ok':
            raise ValueError('failed probe ' + path)
    home = read_page(base + '/').lower()
    if b'<html' not in home or b'<body' not in home:
        raise ValueError('invalid home page')
    if not re.search(rb'<form\b[^>]*action=["\x27]/login["\x27]', read_page(base + '/login'), re.I):
        raise ValueError('login form missing')
    feed = ElementTree.fromstring(read_page(base + '/feed/rss'))
    if feed.tag != 'rss' or feed.find('channel/title') is None:
        raise ValueError('invalid RSS feed')
    if federation:
        actor = base + '/ap/actor'
        document = json.loads(read_page(actor))
        if (not isinstance(document, dict) or document.get('id') != actor
                or document.get('outbox') != actor + '/outbox'):
            raise ValueError('invalid instance actor')
        outbox = json.loads(read_page(actor + '/outbox'))
        if (not isinstance(outbox, dict) or outbox.get('type') != 'OrderedCollection'
                or not isinstance(outbox.get('totalItems'), int)):
            raise ValueError('invalid ActivityPub outbox')
    print('Solitudes release checks passed')


def docker(*args):
    result = subprocess.run(['docker', *args], check=True, text=True,
                            stdout=subprocess.PIPE)
    return result.stdout.strip()


def upgrade(compose_file, base, federation):
    # Pull before downtime. Bleve owns an exclusive filesystem lock, so
    # the replacement must never start while the previous writer is live.
    compose = ['compose', '-f', compose_file]
    container = docker(*compose, 'ps', '-q', 'solitudes')
    if not container or len(container.splitlines()) != 1:
        raise ValueError('expected one running Solitudes container')
    docker(*compose, 'pull', 'solitudes')
    docker(*compose, 'stop', '--timeout', '35', 'solitudes')
    docker(*compose, 'up', '-d', '--no-deps', '--force-recreate', '--pull', 'never',
           '--wait', '--wait-timeout', '120', 'solitudes')
    check(base, federation)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('command', choices=['check', 'upgrade'])
    parser.add_argument('url', type=origin)
    parser.add_argument('--compose', type=Path, default=Path('compose.yml'))
    parser.add_argument('--federation', action='store_true')
    args = parser.parse_args()
    if args.command == 'check':
        check(args.url, args.federation)
    else:
        with args.compose.open('rb') as configuration:
            fcntl.flock(configuration, fcntl.LOCK_EX | fcntl.LOCK_NB)
            upgrade(str(args.compose.resolve()), args.url, args.federation)


if __name__ == '__main__':
    try:
        main()
    except FAILURES as exc:
        sys.exit(f'Release operation failed ({exc})')
