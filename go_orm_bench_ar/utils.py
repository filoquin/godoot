def cuit_check_digit(base):
    """Check digit of a CUIT, from its first 10 digits."""
    weights = (5, 4, 3, 2, 7, 6, 5, 4, 3, 2)
    rest = sum(int(d) * w for d, w in zip(base, weights)) % 11
    digit = 11 - rest
    if digit == 11:
        return 0
    if digit == 10:
        return None  # no valid CUIT with this base
    return digit


def make_cuit(prefix, number):
    """Valid CUIT from a prefix (20, 27, 30...) and an 8 digit number, or None."""
    base = f"{prefix:02d}{number:08d}"
    digit = cuit_check_digit(base)
    return None if digit is None else f"{base}{digit}"
