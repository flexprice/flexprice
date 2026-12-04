Reducto API key:
6c9d0993a0ec97c388d5e0052b2d5c36963f2b2ff4d49eb0fcf308425d0cb56c4db49efbd17c189d8200b6a9d428b365


agent:
Read https://reducto.ai/SKILL.md and follow its setup instructions to use Reducto in this project.

I already have an API key, so skip signup. Save it securely as REDUCTO_API_KEY without printing it:

REDUCTO_API_KEY=6c9d0993a0ec97c388d5e0052b2d5c36963f2b2ff4d49eb0fcf308425d0cb56c4db49efbd17c189d8200b6a9d428b365

Verify the key against the API, then ask me what I want to do with Reducto.


code:
from reducto import Reducto

client = Reducto(api_key="6c9d0993a0ec97c388d5e0052b2d5c36963f2b2ff4d49eb0fcf308425d0cb56c4db49efbd17c189d8200b6a9d428b365")
result = client.parse.run(
    input="https://cdn.reducto.ai/samples/fidelity-example.pdf",
    settings={"model": "r-1"},
)
print(result)