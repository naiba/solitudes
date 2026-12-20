"""Focused release checks. No Docker daemon or external site is used."""
import http.client
import subprocess
import unittest
from unittest.mock import call, patch

import release


class ReleaseTests(unittest.TestCase):
    def test_bad_pages_fail_even_on_http_success(self):
        pages = {
            '/-/live': b'ok\n', '/-/ready': b'ok\n',
            '/': b'<html><body>Blog</body></html>',
            '/login': b'<html><form action="/login"></form></html>',
            '/feed/rss': b'<rss><channel><title>Blog</title></channel></rss>',
            '/ap/actor': b'{"id":"https://blog.example/ap/actor","outbox":"https://blog.example/ap/actor/outbox"}',
            '/ap/actor/outbox': b'{"type":"OrderedCollection","totalItems":0}'
        }
        with patch.object(release, 'read_page', side_effect=lambda url: pages[url.removeprefix('https://blog.example')]):
            release.check('https://blog.example', True)
            for path in pages:
                with self.subTest(path=path), patch.dict(pages, {path: b'<html>maintenance</html>'}):
                    with self.assertRaises(ValueError):
                        release.check('https://blog.example', True)
        for url in ['http://blog.example', 'https://a:b@blog.example', 'https://blog.example/path']:
            with self.assertRaises(ValueError):
                release.origin(url)

    def test_upgrade_requires_one_running_container(self):
        for containers in ('', 'first\nsecond'):
            with self.subTest(containers=containers), patch.object(release, 'docker', return_value=containers) as docker:
                with self.assertRaisesRegex(ValueError, 'one running'):
                    release.upgrade('compose.yaml', 'https://blog.example', False)
                docker.assert_called_once_with('compose', '-f', 'compose.yaml', 'ps', '-q', 'solitudes')

    def test_upgrade_stops_at_first_failure(self):
        compose = ('compose', '-f', 'compose.yaml')
        commands = [
            call(*compose, 'ps', '-q', 'solitudes'),
            call(*compose, 'pull', 'solitudes'),
            call(*compose, 'stop', '--timeout', '35', 'solitudes'),
            call(*compose, 'up', '-d', '--no-deps', '--force-recreate', '--pull', 'never',
                 '--wait', '--wait-timeout', '120', 'solitudes'),
        ]
        for stage, error, count in (
            ('pull', subprocess.CalledProcessError(1, 'pull'), 2),
            ('stop', subprocess.CalledProcessError(1, 'stop'), 3),
            ('up', subprocess.CalledProcessError(1, 'up'), 4),
            ('check', ValueError('invalid RSS feed'), 4),
            ('check', http.client.IncompleteRead(b''), 4),
            ('success', None, 4),
        ):
            def execute(*args):
                if stage in args:
                    raise error
                return 'container' if 'ps' in args else ''

            with self.subTest(stage=stage, error=error), patch.object(release, 'docker', side_effect=execute) as docker, \
                    patch.object(release, 'check', side_effect=error if stage == 'check' else None) as check:
                if error:
                    with self.assertRaises(type(error)) as raised:
                        release.upgrade('compose.yaml', 'https://blog.example', True)
                    self.assertIs(raised.exception, error)
                else:
                    release.upgrade('compose.yaml', 'https://blog.example', True)
                self.assertEqual(docker.call_args_list, commands[:count])
                if stage in ('check', 'success'):
                    check.assert_called_once_with('https://blog.example', True)
                else:
                    check.assert_not_called()
