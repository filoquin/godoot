from odoo.addons.populate.generators.generator import Generator

from ..utils import make_cuit


class ArCuit(Generator):
    """Valid Argentine CUIT numbers (check digit included)."""

    name = "ar.cuit"
    allowed_on = ("char", "value")

    def _next(self, known_vals):
        while True:
            cuit = make_cuit(self.random.choice((20, 23, 27, 30, 33)), self.random.randint(10000000, 99999999))
            if cuit:
                return cuit
